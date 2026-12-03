package tmux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/zigai/gotmux/internal/wire"
)

type controlWireFixture struct {
	c        *Connection
	stdinRd  *os.File
	stdoutWr *os.File
	writes   chan string
	done     chan struct{}
}

func newControlWireFixture(t *testing.T, depth int) *controlWireFixture {
	t.Helper()
	s := localServer(t)
	ctx, cancel := context.WithCancelCause(context.Background())

	o, err := normalizeControlOptions(ControlOptions{
		QueueDepth:       depth,
		QueuedBytes:      65536,
		PaneOutput:       false,
		NoEcho:           false,
		Flags:            nil,
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		FrameBytes:       0,
		EventBytes:       0,
		MaxStreams:       0,
	})
	if err != nil {
		t.Fatal(err)
	}

	inRd, inWr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	outRd, outWr, err := os.Pipe()
	if err != nil {
		_ = inRd.Close()
		_ = inWr.Close()

		t.Fatal(err)
	}

	c := &Connection{
		original:      s,
		identity:      fixtureIdentity(s),
		opts:          o,
		cancel:        cancel,
		stopCh:        make(chan struct{}),
		closed:        false,
		terminal:      nil,
		normal:        false,
		streams:       map[*EventStream]struct{}{},
		eventReserved: 0,
		count:         semaphore.NewWeighted(int64(depth)),
		bytes:         semaphore.NewWeighted(o.QueuedBytes),
		requests:      make(chan *controlRequest, depth),
		frames:        make(chan controlFrame, 1),
		ready:         make(chan error, 1),
		done:          make(chan struct{}),
		cmd:           nil,
		stdin:         inWr,
		stdout:        outRd,
		stderr:        nil,
		diagnostics:   nil,
	}
	cp := *s
	cp.conn = c
	cp.bound = &c.identity
	cp.lifetime = c
	c.server = &cp

	f := &controlWireFixture{
		c:        c,
		stdinRd:  inRd,
		stdoutWr: outWr,
		writes:   make(chan string, 16),
		done:     make(chan struct{}),
	}

	const ready = "TGO-READY:fixture\n"

	c.work.Go(c.reader)
	c.work.Go(func() { c.dispatch(ctx, ready) })

	go func() {
		defer close(f.done)

		r := bufio.NewReader(inRd)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}

			select {
			case f.writes <- line:
			case <-c.stopCh:
				return
			}
		}
	}()

	go func() {
		c.work.Wait()
		close(c.done)
	}()

	handshake := fmt.Sprintf(
		"%%begin 100 1 0\n%s%%end 100 1 0\n%%begin 100 2 0\n%s%%end 100 2 0\n",
		fixtureIdentityRecord(s),
		ready,
	)
	if _, err := io.WriteString(outWr, handshake); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-c.ready:
		if err != nil {
			t.Fatalf("startup handshake failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handshake timeout")
	}

	t.Cleanup(func() {
		_ = outWr.Close()
		_ = inRd.Close()
		_ = c.Close()
	})

	return f
}

func (f *controlWireFixture) waitWrite(t *testing.T) string {
	t.Helper()

	select {
	case s := <-f.writes:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stdin write from Connection")
		return ""
	}
}

func (f *controlWireFixture) assertCleanup(t *testing.T) {
	t.Helper()

	c := f.c

	closeDone := make(chan error, 1)
	start := time.Now()

	go func() {
		closeDone <- c.Close()
	}()

	select {
	case err := <-closeDone:
		dur := time.Since(start)
		if dur > 500*time.Millisecond {
			t.Errorf("c.Close() took %v, exceeded 500ms limit", dur)
		}

		if errors.Is(err, ErrShutdownIncomplete) {
			t.Errorf("c.Close() returned ErrShutdownIncomplete: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("c.Close() deadlocked")
	}

	select {
	case <-c.done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("background goroutines in c.work did not finish cleanly")
	}

	if !c.count.TryAcquire(int64(c.opts.QueueDepth)) {
		t.Errorf("semaphore permit leak: could not acquire all %d count permits", c.opts.QueueDepth)
	} else {
		c.count.Release(int64(c.opts.QueueDepth))
	}

	if !c.bytes.TryAcquire(c.opts.QueuedBytes) {
		t.Errorf("semaphore permit leak: could not acquire all %d byte permits", c.opts.QueuedBytes)
	} else {
		c.bytes.Release(c.opts.QueuedBytes)
	}
}

func TestControlWireFault_TruncatedFrameEOF(t *testing.T) {
	f := newControlWireFixture(t, 1)

	errCh := make(chan error, 1)

	go func() {
		_, err := peerCall(context.Background(), f.c, "req1")
		errCh <- err
	}()

	f.waitWrite(t)

	if _, err := io.WriteString(f.stdoutWr, "%begin 1 4 1\n"); err != nil {
		t.Fatal(err)
	}

	_ = f.stdoutWr.Close()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected request to fail, got nil error")
		}

		if !errors.Is(err, ErrProtocol) {
			t.Errorf("expected error wrapping ErrProtocol, got %v", err)
		}

		if eff := outcomeOf(err).Effect; eff != EffectUnknown {
			t.Errorf("expected EffectUnknown, got %v", eff)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request failure")
	}

	f.assertCleanup(t)
}

func TestControlWireFault_PrematurePipeClosureQueuedRequests(t *testing.T) {
	f := newControlWireFixture(t, 3)
	inflightErr := make(chan error, 1)

	go func() {
		_, err := peerCall(context.Background(), f.c, "inflight")
		inflightErr <- err
	}()

	f.waitWrite(t)

	queued1Err := make(chan error, 1)
	queued2Err := make(chan error, 1)

	go func() {
		_, err := peerCall(context.Background(), f.c, "queued1")
		queued1Err <- err
	}()
	go func() {
		_, err := peerCall(context.Background(), f.c, "queued2")
		queued2Err <- err
	}()

	deadline := time.Now().Add(time.Second)
	for len(f.c.requests) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for requests to queue")
		}

		time.Sleep(time.Millisecond)
	}

	_ = f.stdoutWr.Close()

	select {
	case err := <-inflightErr:
		if err == nil {
			t.Fatal("expected inflight request to fail, got nil")
		}

		if eff := outcomeOf(err).Effect; eff != EffectUnknown {
			t.Errorf("expected inflight EffectUnknown, got %v", eff)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inflight request error")
	}

	for i, ch := range []chan error{queued1Err, queued2Err} {
		select {
		case err := <-ch:
			if err == nil {
				t.Fatalf("expected queued request %d to fail, got nil", i+1)
			}

			if eff := outcomeOf(err).Effect; eff != EffectNotSent {
				t.Errorf("expected queued request %d Effect EffectNotSent, got %v", i+1, eff)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for queued request %d error", i+1)
		}
	}

	f.assertCleanup(t)
}

func TestControlWireFault_UnsolicitedExit(t *testing.T) {
	f := newControlWireFixture(t, 2)

	if _, err := io.WriteString(f.stdoutWr, "%exit\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-f.c.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not close stopCh after exit notification")
	}

	if err := f.c.closedError(); !errors.Is(err, ErrClosed) {
		t.Errorf("expected closedError to wrap ErrClosed, got %v", err)
	}

	if err := f.c.Wait(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("expected Wait to return ErrClosed, got %v", err)
	}

	_, err := peerCall(context.Background(), f.c, "subsequent")
	if !errors.Is(err, ErrClosed) {
		t.Errorf("expected subsequent operation to return ErrClosed, got %v", err)
	}

	if eff := outcomeOf(err).Effect; eff != EffectNotSent {
		t.Errorf("expected subsequent operation Effect EffectNotSent, got %v", eff)
	}

	f.assertCleanup(t)
}

func TestControlWireFault_StreamsDrainEventsQueuedBeforeEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   string
		names []string
	}{
		{name: "exit", end: "%exit\n", names: []string{"sessions-changed", "exit"}},
		{name: "eof", end: "", names: []string{"sessions-changed"}},
		{name: "protocol error", end: "%begin 1 4 1\n", names: []string{"sessions-changed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newControlWireFixture(t, 2)

			stream, err := f.c.Events(t.Context(), EventOptions{})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := io.WriteString(f.stdoutWr, "%sessions-changed\n"+tc.end); err != nil {
				t.Fatal(err)
			}

			_ = f.stdoutWr.Close()

			select {
			case <-f.c.stopCh:
			case <-time.After(2 * time.Second):
				t.Fatal("connection did not stop")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			var names []string

			for {
				event, err := stream.Next(ctx)
				if err != nil {
					if !errors.Is(err, ErrClosed) {
						t.Fatalf("terminal error = %v, want ErrClosed", err)
					}

					break
				}

				names = append(names, event.RawName())
			}

			if !slices.Equal(names, tc.names) {
				t.Fatalf("events = %q, want %q", names, tc.names)
			}

			assertStreamWatcherReleased(t, stream)
			f.assertCleanup(t)
		})
	}
}

func TestControlWireFault_DisposalDiscardsDrainingStream(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dispose func(t *testing.T, f *controlWireFixture, stream *EventStream, endLifetime context.CancelFunc)
	}{
		{
			name: "stream close",
			dispose: func(t *testing.T, _ *controlWireFixture, stream *EventStream, _ context.CancelFunc) {
				t.Helper()

				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "connection close",
			dispose: func(t *testing.T, f *controlWireFixture, _ *EventStream, _ context.CancelFunc) {
				t.Helper()
				f.assertCleanup(t)
			},
		},
		{
			name: "lifetime cancel",
			dispose: func(t *testing.T, _ *controlWireFixture, _ *EventStream, endLifetime context.CancelFunc) {
				t.Helper()
				endLifetime()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newControlWireFixture(t, 2)

			life, endLifetime := context.WithCancel(t.Context())
			defer endLifetime()

			stream, err := f.c.Events(life, EventOptions{})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := io.WriteString(f.stdoutWr, "%sessions-changed\n%exit\n"); err != nil {
				t.Fatal(err)
			}

			_ = f.stdoutWr.Close()

			select {
			case <-f.c.stopCh:
			case <-time.After(2 * time.Second):
				t.Fatal("connection did not stop")
			}

			tc.dispose(t, f, stream, endLifetime)

			event, err := stream.Next(context.Background())
			if err == nil {
				t.Fatalf("Next after disposal delivered %q", event.RawName())
			}

			stream.mu.Lock()
			queued, retained := len(stream.queue), stream.bytes
			stream.mu.Unlock()

			if queued != 0 || retained != 0 {
				t.Fatalf("disposed stream retained %d events, %d bytes", queued, retained)
			}

			assertStreamWatcherReleased(t, stream)
			f.assertCleanup(t)
		})
	}
}

// The test holds the stream lock so the first Close stalls while discarding the queue.
func TestControlWireFault_ConcurrentCloseWaitsForDrainingDisposal(t *testing.T) {
	f := newControlWireFixture(t, 2)

	stream, err := f.c.Events(t.Context(), EventOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(f.stdoutWr, "%sessions-changed\n%exit\n"); err != nil {
		t.Fatal(err)
	}

	_ = f.stdoutWr.Close()

	select {
	case <-f.c.done:
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not finish")
	}

	stream.mu.Lock()

	first := make(chan error, 1)

	go func() { first <- f.c.Close() }()

	deadline := time.Now().Add(2 * time.Second)

	for {
		f.c.mu.Lock()
		claimed := f.c.draining == nil
		f.c.mu.Unlock()

		if claimed {
			break
		}

		if time.Now().After(deadline) {
			stream.mu.Unlock()
			t.Fatal("first Close did not start disposing draining streams")
		}

		runtime.Gosched()
	}

	second := make(chan error, 1)

	go func() { second <- f.c.Close() }()

	select {
	case err := <-second:
		queued := len(stream.queue)
		stream.mu.Unlock()
		t.Fatalf(
			"second Close returned %v while the draining stream still held %d events",
			err,
			queued,
		)
	case <-time.After(100 * time.Millisecond):
	}

	stream.mu.Unlock()

	for _, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			if errors.Is(err, ErrShutdownIncomplete) {
				t.Fatalf("Close = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not return after disposal")
		}
	}

	if event, err := stream.Next(context.Background()); err == nil {
		t.Fatalf("Next after Close delivered %q", event.RawName())
	}

	assertStreamWatcherReleased(t, stream)
	f.assertCleanup(t)
}

// The per-stream watcher goroutine exits once the stream is drained.
func assertStreamWatcherReleased(t *testing.T, stream *EventStream) {
	t.Helper()

	select {
	case <-stream.drained:
	case <-time.After(2 * time.Second):
		t.Fatal("stream watcher still waiting for the stream to drain")
	}
}

func TestControlWireFault_OutputLimitExceeded(t *testing.T) {
	f := newControlWireFixture(t, 2)

	garbageDone := make(chan struct{})
	go func() {
		defer close(garbageDone)

		chunk := bytes.Repeat([]byte("A"), 64*1024)

		total := 0
		for total < 10<<20 {
			_, err := f.stdoutWr.Write(chunk)
			if err != nil {
				return
			}

			total += len(chunk)
		}
	}()

	select {
	case <-f.c.stopCh:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not stop after exceeding OutputBytes limit")
	}

	<-garbageDone

	if err := f.c.closedError(); !errors.Is(err, ErrOutputLimit) {
		t.Errorf("expected closedError to wrap ErrOutputLimit, got %v", err)
	}

	if err := f.c.Wait(context.Background()); !errors.Is(err, ErrOutputLimit) {
		t.Errorf("expected Wait to return ErrOutputLimit, got %v", err)
	}

	f.assertCleanup(t)
}

func TestControlStartupBindsVerifiedIdentity(t *testing.T) {
	s := localServer(t)

	_, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	for name, stdout := range map[string]string{
		"missing identity record": "",
		"unsupported version":     string(wire.EncodeRecord([]string{"42", "100", s.endpoint.String(), "3.2", ""})),
		"two identity records":    fixtureIdentityRecord(s) + fixtureIdentityRecord(s),
	} {
		t.Run(name, func(t *testing.T) {
			if err := testConnection(s, cancel).verifyStartup([]byte(stdout)); err == nil {
				t.Fatal("startup accepted without one supported identity record")
			}
		})
	}

	c := testConnection(s, cancel)
	if err := c.verifyStartup([]byte(fixtureIdentityRecord(s))); err != nil {
		t.Fatal(err)
	}

	if !c.server.bound.sameDaemon(fixtureIdentity(s)) || c.server.bound.Generation != c.generation {
		t.Fatalf(
			"bound identity = %+v, want fixture daemon with generation %d",
			*c.server.bound,
			c.generation,
		)
	}

	if v := c.verified().Version; v.Major != 3 || v.Minor != 8 {
		t.Fatalf("verified version = %+v, want 3.8", v)
	}
}

func TestControlStartFailureClosesPipes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts descriptors with /proc/self/fd")
	}

	dir := t.TempDir()

	binary := filepath.Join(dir, "tmux")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(binary, 0o700); err != nil {
		t.Fatal(err)
	}

	s, err := New(testConfig(binary, filepath.Join(dir, "socket")))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(binary); err != nil {
		t.Fatal(err)
	}

	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)

	count := func() int {
		files, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}

		return len(files)
	}
	before := count()

	for range 12 {
		ctx, cancel := context.WithCancelCause(context.Background())
		c := testConnection(s, cancel)
		err := s.setupControlProcess(ctx, c, nil, cancel)
		cancel(nil)

		if err == nil {
			t.Fatal("expected missing-executable start failure")
		}
	}

	after := count()
	if after != before {
		t.Fatalf(
			"12 failed starts retained %d descriptors before GC (before=%d after=%d)",
			after-before,
			before,
			after,
		)
	}
}

func testConnection(s *Server, cancel context.CancelCauseFunc) *Connection {
	opts, _ := normalizeControlOptions(ControlOptions{
		PaneOutput:       false,
		NoEcho:           false,
		Flags:            nil,
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		QueueDepth:       0,
		QueuedBytes:      0,
		FrameBytes:       0,
		EventBytes:       0,
		MaxStreams:       0,
	})

	return newConnection(s, opts, cancel)
}

func TestControlRootArgsHonorsOverrides(t *testing.T) {
	s := localServer(t)

	args := s.controlRootArgs(ControlOptions{
		UTF8:             UTF8Omit,
		Colors256:        true,
		TerminalFeatures: []string{"RGB"},
	})
	if slices.Contains(args, "-u") {
		t.Fatalf("controlRootArgs with UTF8Omit still contains -u: %v", args)
	}

	if !slices.Contains(args, "-2") {
		t.Fatalf("controlRootArgs with Colors256 missing -2: %v", args)
	}

	if !slices.Contains(args, "-T") || !slices.Contains(args, "RGB") {
		t.Fatalf("controlRootArgs with TerminalFeatures missing -T RGB: %v", args)
	}
}

func TestVerifyStartupRejectsMalformedClientRecord(t *testing.T) {
	s := localServer(t)

	_, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	c := testConnection(s, cancel)

	raw := encodeNetstringRecord([]string{
		"42",
		"100",
		s.endpoint.String(),
		"3.6",
		"1",
		"/dev/pts/1",
		"/dev/pts/1",
		"not-a-pid",
		"100",
		"100",
		"80",
		"24",
		"$0",
		"1",
		"0",
		"utf8",
	})
	if err := c.verifyStartup([]byte(raw)); err == nil {
		t.Fatalf("verifyStartup accepted malformed client record")
	}
}

func TestConnectionClientInfoClonesFlags(t *testing.T) {
	s := localServer(t)

	_, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	c := testConnection(s, cancel)
	c.cachedClientInfo = ClientInfo{Flags: []string{"focused", "utf8"}}
	c.hasClient = true

	snap1, ok := c.ClientInfo()
	if !ok {
		t.Fatal("expected cached ClientInfo")
	}

	snap1.Flags[0] = "mutated"

	snap2, ok := c.ClientInfo()
	if !ok || snap2.Flags[0] != "focused" {
		t.Fatalf("ClientInfo Flags aliased cache: %v", snap2.Flags)
	}
}

func TestCollectDrainsBufferedStartupErrorAfterStop(t *testing.T) {
	s := localServer(t)

	for range 32 {
		_, cancel := context.WithCancelCause(t.Context())

		c := testConnection(s, cancel)
		c.frames <- controlFrame{
			id:     frameID{time: 1, number: 1, flags: 0},
			data:   []byte("can't find session: $0\n"),
			failed: true,
		}

		c.stop(ErrClosed, false)

		_, err := c.collect(t.Context(), "TGO-READY:nonce\n", 4096, 4096)

		cancel(nil)

		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("collect after stop err = %v, want ErrNotFound", err)
		}
	}
}

func encodeNetstringRecord(values []string) string {
	var b strings.Builder

	b.WriteString(wire.RecordPrefix)
	b.WriteString(strconv.Itoa(len(values)))
	b.WriteByte(':')

	for _, v := range values {
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
		b.WriteByte(',')
	}

	b.WriteByte('\n')

	return b.String()
}
