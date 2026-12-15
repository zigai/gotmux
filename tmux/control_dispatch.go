package tmux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

const readerBufferSize = 32 << 10

const (
	requestQueued uint32 = iota
	requestInFlight
	requestDelivered
	requestCanceled
)

const controlWireOverhead int64 = 128

type controlRequest struct {
	done     <-chan struct{}
	deadline time.Time
	plan     plan
	bytes    int64
	stdout   int64
	stderr   int64
	result   chan controlReply
	//exhaustruct:optional
	state atomic.Uint32
}

type controlReply struct {
	result Result
	err    error
}

func (c *Connection) reader() {
	var inReader io.Reader = c.stdout
	if c.opts.NoEcho {
		inReader = newControlStreamReader(c.stdout)
	}

	r := bufio.NewReaderSize(inReader, readerBufferSize)
	for {
		unit, err := readControlUnit(r, c.opts.FrameBytes, c.publish)
		if err != nil {
			if c.closedError() == nil {
				c.stop(errors.Join(ErrProtocol, err), false)
			}

			return
		}

		if unit.event != nil {
			c.publish(unit.event)

			if unit.event.RawName() == "exit" {
				c.markSessionExited()
				c.stop(ErrClosed, false)

				return
			}

			continue
		}

		select {
		case c.frames <- *unit.frame:
		case <-c.stopCh:
			return
		}
	}
}

func (c *Connection) collect(
	ctx context.Context,
	nonce string,
	outLimit int64,
	errLimit int64,
) (Result, error) {
	return c.collectRequest(ctx.Done(), nonce, outLimit, errLimit, true)
}

// collectRequest gathers frames until nonce. During startup, tmux reports the client's
// own command line with unflagged frames, so a failed unflagged frame is that command's
// failure rather than unrelated protocol output.
func (c *Connection) collectRequest(
	done <-chan struct{},
	nonce string,
	outLimit int64,
	errLimit int64,
	startup bool,
) (Result, error) {
	result := Result{Stdout: []byte{}, Stderr: []byte{}, ExitCode: -1}

	var (
		failure error
		drain   <-chan time.Time
		timer   *time.Timer
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-c.stopCh:
			if c.drainCollectFrames(nonce, startup, &result, outLimit, errLimit, &failure) {
				return result, failure
			}

			return result, errors.Join(failure, c.closedError())
		case <-done:
			failure = errors.Join(failure, context.Canceled)
			done = nil
			timer = time.NewTimer(shutdownBudget)
			drain = timer.C
		case <-drain:
			c.stop(errors.Join(ErrProtocol, ErrShutdownIncomplete), false)
			return result, errors.Join(failure, ErrProtocol, ErrShutdownIncomplete)
		case f := <-c.frames:
			if c.handleCollectFrame(f, nonce, startup, &result, outLimit, errLimit, &failure) {
				return result, failure
			}
		}
	}
}

func (c *Connection) drainCollectFrames(
	nonce string,
	startup bool,
	result *Result,
	outLimit int64,
	errLimit int64,
	failure *error,
) bool {
	for {
		select {
		case f := <-c.frames:
			if c.handleCollectFrame(f, nonce, startup, result, outLimit, errLimit, failure) {
				return true
			}
		default:
			return false
		}
	}
}

func appendFrameData(dst *[]byte, data []byte, limit int64) bool {
	if len(*dst) == 0 && int64(len(data)) <= limit {
		*dst = data

		return true
	}

	left := limit - int64(len(*dst))
	if int64(len(data)) > left {
		if left > 0 {
			*dst = append(*dst, data[:left]...)
		}

		return false
	}

	*dst = append(*dst, data...)

	return true
}

func (c *Connection) handleCollectFrame(
	f controlFrame,
	nonce string,
	startup bool,
	result *Result,
	outLimit int64,
	errLimit int64,
	failure *error,
) bool {
	if bytes.Equal(f.data, []byte(nonce)) && !f.failed {
		return true
	}

	if f.id.flags == 0 && !f.libraryOutput() {
		switch {
		case len(f.data) == 0 || !f.failed:
			return false
		case !startup:
			*failure = errors.Join(*failure, ErrProtocol)
			return false
		}
	}

	if f.failed {
		if !appendFrameData(&result.Stderr, f.data, errLimit) {
			*failure = errors.Join(*failure, ErrOutputLimit)
		}

		*failure = errors.Join(*failure, ErrControlCommandFailed, classifyStderr(f.data))
	} else if !appendFrameData(&result.Stdout, f.data, outLimit) {
		*failure = errors.Join(*failure, ErrOutputLimit)
	}

	return false
}

// libraryOutput reports whether an unflagged frame carries a record or guard marker that this library emitted.
func (f controlFrame) libraryOutput() bool {
	return bytes.HasPrefix(f.data, []byte("TGO-GUARD-1:")) ||
		bytes.HasPrefix(f.data, []byte("TGO1:"))
}

func (c *Connection) releaseRequest(
	r *controlRequest,
) {
	c.bytes.Release(r.bytes)
	c.count.Release(1)
}

func (c *Connection) deliver(r *controlRequest, result Result, err error, effect Effect) {
	if err != nil {
		err = &CommandError{
			Command: planName(r.plan),
			Result:  cloneResult(result),
			Outcome: Outcome{Effect: effect, Steps: nil, Created: nil},
			Timeout: TimeoutSourceNone,
			Err:     err,
		}
	}

	c.releaseRequest(r)
	r.state.Store(requestDelivered)

	r.result <- controlReply{result: result, err: err}
}

func (c *Connection) performStartupHandshake(ctx context.Context, nonce string) error {
	startupCtx, cancel := context.WithTimeout(ctx, c.original.config.Limits.CommandTimeout)
	defer cancel()

	result, err := c.collect(
		startupCtx,
		nonce,
		c.original.config.Limits.OutputBytes,
		c.original.config.Limits.OutputBytes,
	)
	if err == nil {
		err = c.verifyStartup(result.Stdout)
	} else {
		cmdName := c.startupCommand
		if cmdName == "" {
			cmdName = "attach-session"
		}

		err = &CommandError{
			Command: cmdName,
			Result:  cloneResult(result),
			Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
			Timeout: contextSource(ctx.Done(), err),
			Err:     err,
		}
	}

	c.ready <- err

	if err != nil {
		c.stop(err, false)
	}

	return err
}

// verifyStartup binds the connection to the daemon that answered the identity record
// sent in its attach command, and caches the control client's own handle if present.
func (c *Connection) verifyStartup(stdout []byte) error {
	values, rest, err := wire.ParseRecordSlice(stdout)
	if err != nil || len(rest) != 0 {
		return decodeError("server", "record", wire.ErrRecord)
	}

	idLen := len(schema.Identity)
	fullLen := idLen + len(schema.Client)

	if len(values) != idLen && len(values) != fullLen {
		return decodeError("server", "record", wire.ErrRecord)
	}

	info, err := c.server.serverInfoRecord(rawRecord{
		fields: schema.Identity,
		values: values[:idLen],
	})
	if err != nil {
		return err
	}

	c.identity = info.Identity
	c.info = info

	if len(values) == fullLen {
		clientRec := rawRecord{
			fields:   schema.Client,
			values:   values[idLen:],
			identity: &c.info,
		}

		clientInfo, decErr := c.lookupServer().decodeClientRecord(clientRec, &c.identity)
		if decErr != nil {
			return decErr
		}

		c.clientMu.Lock()
		c.cachedClient = clientInfo.Handle()
		c.cachedClientInfo = clientInfo
		c.hasClient = true
		c.clientMu.Unlock()
	}

	return nil
}

func (c *Connection) verified() ServerInfo { return c.info }

func (c *Connection) drainRequests() {
	for {
		select {
		case r := <-c.requests:
			c.deliver(r, failedResult(), c.closedError(), EffectNotSent)
		default:
			return
		}
	}
}

func (c *Connection) nextDoneToken() (string, error) {
	if c.donePrefix == "" {
		return token("TGO-DONE:")
	}

	return c.donePrefix + strconv.FormatUint(c.reqSeq.Add(1), 10) + "\n", nil
}

func (c *Connection) buildRequestWire(r *controlRequest) (string, string, error) {
	text, err := r.plan.text()
	if err != nil {
		return "", "", err
	}

	nonce, err := c.nextDoneToken()
	if err != nil {
		return "", "", err
	}

	// Read-only control clients may run list-clients but not display-message.
	nonceTrimmed := strings.TrimSuffix(nonce, "\n")
	pidStr := strconv.Itoa(c.clientPID)
	suffix := `list-clients "-F" "` + nonceTrimmed + `" "-f" "#{==:#{client_pid},` + pidStr + `}"` + "\n"

	if int64(len(text)+len(suffix)) > r.bytes {
		return "", "", ErrInputLimit
	}

	return text + suffix, nonce, nil
}

func (c *Connection) dispatchRequest(r *controlRequest) bool {
	if err := c.closedError(); err != nil {
		c.deliver(r, failedResult(), err, EffectNotSent)
		return true
	}

	select {
	case <-r.done:
		c.deliver(r, failedResult(), context.Canceled, EffectNotSent)
		return true
	default:
	}

	if !r.state.CompareAndSwap(requestQueued, requestInFlight) {
		c.deliver(r, failedResult(), context.Canceled, EffectNotSent)
		return true
	}

	payload, nonce, err := c.buildRequestWire(r)
	if err != nil {
		c.deliver(r, failedResult(), err, EffectNotSent)
		return true
	}

	deadline := time.Now().Add(shutdownBudget)
	if !r.deadline.IsZero() {
		deadline = r.deadline.Add(shutdownBudget)
	}

	_ = c.stdin.SetWriteDeadline(deadline)

	if _, err := io.WriteString(c.stdin, payload); err != nil {
		c.stop(err, false)
		c.deliver(r, failedResult(), err, EffectUnknown)

		return false
	}

	result, err := c.collectRequest(r.done, nonce, r.stdout, r.stderr, false)

	effect := EffectUnknown
	if err == nil {
		effect = EffectConfirmed
	}

	c.deliver(r, result, err, effect)

	return true
}

func (c *Connection) dispatch(ctx context.Context, nonce string) {
	defer func() {
		c.stop(context.Cause(ctx), false)
		c.drainRequests()
	}()

	if err := c.performStartupHandshake(ctx, nonce); err != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case r := <-c.requests:
			if !c.dispatchRequest(r) {
				return
			}
		}
	}
}

func (c *Connection) run(ctx context.Context, op *operation, p plan, n int64) (Result, error) {
	failed := func(err error) (Result, error) {
		r := failedResult()

		return r, &CommandError{
			Command: planName(p),
			Result:  r,
			Outcome: Outcome{Effect: EffectNotSent, Steps: nil, Created: nil},
			Timeout: contextSource(op.callerDone, err),
			Err:     err,
		}
	}
	if p.mode == replyRaw {
		return failed(
			unsupportedControl(
				"ambiguous raw/control output; explicitly use subprocess transport",
				ErrTransportUnsupported,
			),
		)
	}

	if n > c.opts.QueuedBytes {
		return failed(ErrResourceLimit)
	}

	if err := ctx.Err(); err != nil {
		return failed(err)
	}

	if err := c.closedError(); err != nil {
		return failed(err)
	}

	if err := c.acquireCapacity(ctx, n); err != nil {
		return failed(err)
	}

	r := &controlRequest{
		done:     ctx.Done(),
		deadline: requestDeadline(ctx),
		plan:     p,
		bytes:    n,
		stdout:   max(op.output, 0),
		stderr:   max(op.stderr, 0),
		result:   make(chan controlReply, 1),
	}

	if err := c.enqueueRequest(r); err != nil {
		return failed(err)
	}

	select {
	case v := <-r.result:
		return v.result, v.err
	case <-ctx.Done():
		return c.abortRequest(r, p, contextSource(op.callerDone, ctx.Err()), ctx.Err())
	case <-c.stopCh:
		return c.abortRequest(r, p, TimeoutSourceNone, c.closedError())
	}
}

func (c *Connection) abortRequest(
	r *controlRequest,
	p plan,
	timeout TimeoutSource,
	err error,
) (Result, error) {
	if v, ok := checkDeliveredOrState(r); ok {
		return v.result, v.err
	}

	if r.state.CompareAndSwap(requestQueued, requestCanceled) {
		result := failedResult()

		return result, &CommandError{
			Command: planName(p),
			Result:  result,
			Outcome: Outcome{Effect: EffectNotSent, Steps: nil, Created: nil},
			Timeout: timeout,
			Err:     err,
		}
	}

	if v, ok := checkDeliveredOrState(r); ok {
		return v.result, v.err
	}

	result := failedResult()

	return result, &CommandError{
		Command: planName(p),
		Result:  result,
		Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
		Timeout: timeout,
		Err:     err,
	}
}

func checkDeliveredOrState(r *controlRequest) (controlReply, bool) {
	if r.state.Load() == requestDelivered {
		return <-r.result, true
	}

	return checkDelivered(r)
}

func checkDelivered(r *controlRequest) (controlReply, bool) {
	select {
	case v := <-r.result:
		return v, true
	default:
		return controlReply{result: Result{Stdout: nil, Stderr: nil, ExitCode: 0}, err: nil}, false
	}
}

func (c *Connection) acquireCapacity(ctx context.Context, n int64) error {
	if c.count.TryAcquire(1) {
		if c.bytes.TryAcquire(n) {
			return nil
		}

		c.count.Release(1)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-c.stopCh:
			cancel()
		case <-runCtx.Done():
		}
	}()

	if err := c.count.Acquire(runCtx, 1); err != nil {
		return errors.Join(err, c.closedError())
	}

	if err := c.bytes.Acquire(runCtx, n); err != nil {
		c.count.Release(1)
		return errors.Join(err, c.closedError())
	}

	return nil
}

func requestDeadline(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}

	return time.Time{}
}

func (c *Connection) enqueueRequest(r *controlRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		c.releaseRequest(r)
		return errors.Join(ErrClosed, c.terminal)
	}

	select {
	case c.requests <- r:
		return nil
	default:
		c.releaseRequest(r)
		return ErrResourceLimit
	}
}
