package tmux

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
)

type operation struct {
	callerDone <-chan struct{}
	close      context.CancelFunc
	output     int64
	stderr     int64
	input      int64
}

func (s *Server) begin(ctx context.Context) (context.Context, *operation, error) {
	return s.beginWithin(ctx, true)
}

// beginCallerBounded starts an operation bounded only by the caller's context.
func (s *Server) beginCallerBounded(ctx context.Context) (context.Context, *operation, error) {
	return s.beginWithin(ctx, false)
}

func (s *Server) beginWithin(
	ctx context.Context,
	commandTimeout bool,
) (context.Context, *operation, error) {
	if s == nil || s.runner == nil {
		return nil, nil, ErrInvalidHandle
	}

	if ctx == nil {
		return nil, nil, invalid("nil context")
	}

	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, nil, unsupported("platform " + runtime.GOOS)
	}

	if s.lifetime != nil {
		if err := s.lifetime.closedError(); err != nil {
			return nil, nil, err
		}
	}

	var (
		opCtx  context.Context
		cancel context.CancelFunc
	)

	if commandTimeout {
		opCtx, cancel = context.WithTimeout(ctx, s.config.Limits.CommandTimeout)
	} else {
		opCtx, cancel = context.WithCancel(ctx)
	}

	return opCtx, &operation{
		callerDone: ctx.Done(),
		close:      cancel,
		output:     s.config.Limits.OutputBytes,
		stderr:     s.config.Limits.OutputBytes,
		input:      s.config.Limits.InputBytes,
	}, nil
}

func (s *Server) executeProcess(
	ctx context.Context,
	op *operation,
	args []string,
	input []byte,
) (Result, error) {
	result, started, err := s.runner.run(ctx, args, input, max(op.output, 0), max(op.stderr, 0))
	op.output -= int64(len(result.Stdout))
	op.stderr -= int64(len(result.Stderr))

	if err == nil {
		return result, nil
	}

	klass := classifyStderr(result.Stderr)
	if klass != nil {
		err = errors.Join(klass, err)
	}

	effect := EffectNotSent
	if started &&
		(len(result.Stdout) > 0 || (!errors.Is(klass, ErrNoServer) && !errors.Is(klass, os.ErrPermission))) {
		effect = EffectUnknown
	}

	return result, &CommandError{
		Command: "process",
		Result:  cloneResult(result),
		Outcome: Outcome{Effect: effect, Steps: nil, Created: nil},
		Timeout: contextSource(op.callerDone, err),
		Err:     err,
	}
}

func isNotFoundStderr(s string) bool {
	for _, prefix := range []string{
		"can't find pane:",
		"can't find window:",
		"can't find session:",
		"can't find client:",
		"no such session:",
		"no such buffer:",
		"no buffer ",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}

	return false
}

func isNoServerStderr(s string) bool {
	return strings.HasPrefix(s, "error connecting to ") ||
		strings.HasPrefix(s, "no server running on ")
}

func classifyStderr(data []byte) error {
	s := strings.TrimRight(string(data), "\r\n")
	if isNoServerStderr(s) {
		if strings.HasPrefix(s, "error connecting to ") &&
			(strings.HasSuffix(s, " (Permission denied)") || strings.HasSuffix(s, " (Operation not permitted)")) {
			return os.ErrPermission
		}

		return ErrNoServer
	}

	if isNotFoundStderr(s) {
		return ErrNotFound
	}

	if strings.HasPrefix(s, "duplicate session: ") {
		return ErrAlreadyExists
	}

	if strings.HasPrefix(s, "client is read-only") {
		return ErrTransportUnsupported
	}

	if strings.HasPrefix(s, "multiple sessions:") || strings.HasPrefix(s, "ambiguous ") {
		return ErrAmbiguousTarget
	}

	return nil
}

func (s *Server) execute(
	ctx context.Context,
	op *operation,
	p plan,
	g *guard,
	input []byte,
) (Result, error) {
	cmdName := planName(p)

	failed := func(err error) (Result, error) {
		r := failedResult()

		return r, &CommandError{
			Command: cmdName,
			Result:  r,
			Outcome: notSentOutcome(),
			Timeout: contextSource(op.callerDone, err),
			Err:     err,
		}
	}

	if err := ctx.Err(); err != nil {
		return failed(err)
	}

	if s.lifetime != nil {
		if err := s.lifetime.closedError(); err != nil {
			return failed(err)
		}
	}

	g, p = s.resolveGuard(p, g)

	var args []string

	if s.conn == nil {
		var err error

		args, err = p.argv()
		if err != nil {
			return failed(err)
		}
	}

	n, err := s.checkInputLimit(op, p, args, input)
	if err != nil {
		return failed(err)
	}

	r, err := s.dispatchPlan(ctx, op, p, args, n, input)
	if g != nil {
		r, err = g.unwrap(r, err)
	}

	if err != nil {
		if ce, ok := errors.AsType[*CommandError](err); ok {
			ce.Command = cmdName
		}

		return r, err
	}

	if err = ctx.Err(); err != nil {
		return r, &CommandError{
			Command: cmdName,
			Result:  cloneResult(r),
			Outcome: Outcome{Effect: EffectConfirmed, Steps: nil, Created: nil},
			Timeout: contextSource(op.callerDone, err),
			Err:     err,
		}
	}

	return r, nil
}

func planName(p plan) string {
	if len(p.nodes) == 1 {
		return p.nodes[0].name
	}

	return "sequence"
}

func (s *Server) checkInputLimit(
	op *operation,
	p plan,
	args []string,
	input []byte,
) (int64, error) {
	budget := op.input - int64(len(input))
	if budget < 0 {
		return 0, ErrInputLimit
	}

	var (
		total int64
		err   error
	)

	if s.conn != nil {
		total, err = p.size(budget - controlWireOverhead)
		total += controlWireOverhead
	} else {
		total, err = argvSize(args, budget)
	}

	if err != nil {
		return 0, err
	}

	op.input = budget - total

	return total, nil
}

func (s *Server) resolveGuard(p plan, g *guard) (*guard, plan) {
	g = s.effectiveGuard(g)
	if g != nil {
		p = g.wrap(p)
	}

	return g, p
}

func (s *Server) effectiveGuard(g *guard) *guard {
	if s.bound != nil && g == nil {
		return newGuard(*s.bound)
	}

	return g
}

func (s *Server) dispatchPlan(
	ctx context.Context,
	op *operation,
	p plan,
	args []string,
	n int64,
	input []byte,
) (Result, error) {
	if s.conn != nil {
		if input != nil {
			return failedResult(), unsupportedControl("stdin over control", ErrTransportUnsupported)
		}

		r, err := s.conn.run(ctx, op, p, n)
		op.output -= int64(len(r.Stdout))
		op.stderr -= int64(len(r.Stderr))

		return r, err
	}

	base := s.baseArgs(p.allowStart)
	fullArgs := make([]string, 0, len(base)+len(args))
	fullArgs = append(fullArgs, base...)
	fullArgs = append(fullArgs, args...)

	return s.executeProcess(ctx, op, fullArgs, input)
}
