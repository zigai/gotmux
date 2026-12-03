package tmux

import (
	"context"
	"errors"
	"sync"
)

// ManagedControlOptions configures a persistent, auto-reattaching [ManagedControl] client.
//
//exhaustruct:optional
type ManagedControlOptions struct {
	// Control configures the underlying control mode client.
	Control ControlOptions

	// PreferredSession optionally prefers attaching to a specific session ID when it exists.
	PreferredSession SessionID
}

// ManagedControl maintains a persistent control mode [Connection] against a [Server],
// automatically reattaching to an available live session if the attached session exits.
// Unlike [Server.OpenControl], it is designed for long-lived daemons that want sub-millisecond
// reads and mutations with automatic recovery and subprocess routing for operations that
// control mode does not support.
type ManagedControl struct {
	server  *Server
	opts    ManagedControlOptions
	closeCh chan struct{}
	//exhaustruct:optional
	closeMu sync.Mutex
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	conn *Connection
	//exhaustruct:optional
	attachDone chan struct{}
	//exhaustruct:optional
	closed bool
}

// ManagedControl creates an opt-in persistent control manager for this server.
// The control connection is opened lazily on first use and reattached automatically if
// the attached session terminates. Call [ManagedControl.Close] when finished.
func (s *Server) ManagedControl(opts ManagedControlOptions) (*ManagedControl, error) {
	if s == nil || s.runner == nil || s.conn != nil || s.bound != nil {
		return nil, opError("Server.ManagedControl", ErrInvalidHandle)
	}

	if opts.PreferredSession != "" && !opts.PreferredSession.Valid() {
		return nil, opError("Server.ManagedControl", invalid("preferred session ID"))
	}

	norm, err := normalizeControlOptions(opts.Control)
	if err != nil {
		return nil, opError("Server.ManagedControl", err)
	}

	opts.Control = norm

	return &ManagedControl{
		server:  s,
		opts:    opts,
		closeCh: make(chan struct{}),
	}, nil
}

// Connection returns a live control [Connection], opening or reattaching to an available
// session on the server as needed. Returns [ErrClosed] after [ManagedControl.Close],
// [ErrNoServer] if no daemon is running, or [ErrNotFound] if no sessions exist.
func (m *ManagedControl) Connection(ctx context.Context) (*Connection, error) {
	if m == nil || m.server == nil {
		return nil, opError("ManagedControl.Connection", ErrInvalidHandle)
	}

	if ctx == nil {
		return nil, opError("ManagedControl.Connection", invalid("nil context"))
	}

	for {
		conn, old, wait, err := m.claimConnection()
		if err != nil {
			return nil, opError("ManagedControl.Connection", err)
		}

		if conn != nil {
			return conn, nil
		}

		if wait != nil {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, opError("ManagedControl.Connection", ctx.Err())
			}
		}

		return m.replaceConnection(ctx, old)
	}
}

// Server returns a control-mode [*Server] backed by the active connection, reattaching
// automatically if needed.
func (m *ManagedControl) Server(ctx context.Context) (*Server, error) {
	conn, err := m.Connection(ctx)
	if err != nil {
		return nil, opError("ManagedControl.Server", err)
	}

	return conn.Server(), nil
}

// SubprocessServer returns a subprocess [*Server] bound to the active connection's daemon
// when connected, or the base subprocess [*Server] when not attached.
func (m *ManagedControl) SubprocessServer() (*Server, error) {
	sub, _, err := m.subprocessServer()
	if err != nil {
		return nil, opError("ManagedControl.SubprocessServer", err)
	}

	return sub, nil
}

// Read executes request over the persistent control connection when record-framed,
// retrying once after reattaching if the attached session exited. Requests requiring
// subprocess transport automatically run via [ManagedControl.SubprocessServer].
func (m *ManagedControl) Read(ctx context.Context, request ReadRequest) (ReadResult, error) {
	if m == nil || m.server == nil {
		return ReadResult{}, opError("ManagedControl.Read", ErrInvalidHandle)
	}

	if request.requiresSubprocess() {
		return m.readSubprocess(ctx, request)
	}

	return m.readControl(ctx, request)
}

// CapturePanes captures panes using a subprocess server bound to the active daemon when attached.
func (m *ManagedControl) CapturePanes(
	ctx context.Context,
	panes []Pane,
	opts CaptureOptions,
) ([]PaneCapture, error) {
	sub, err := m.SubprocessServer()
	if err != nil {
		return nil, opError("ManagedControl.CapturePanes", err)
	}

	return sub.CapturePanes(ctx, panes, opts)
}

// Close permanently shuts down this manager and closes any active control connection.
func (m *ManagedControl) Close() error {
	if m == nil {
		return nil
	}

	m.closeMu.Lock()
	defer m.closeMu.Unlock()

	m.mu.Lock()
	if !m.closed {
		m.closed = true

		if m.closeCh != nil {
			close(m.closeCh)
		}
	}

	wait := m.attachDone
	m.mu.Unlock()

	if wait != nil {
		<-wait
	}

	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()

	if conn == nil {
		return nil
	}

	err := conn.Close()
	if errors.Is(err, ErrShutdownIncomplete) {
		// Retain m.conn so a later Close can wait for the unfinished shutdown.
		return err
	}

	m.mu.Lock()
	if m.conn == conn {
		m.conn = nil
	}
	m.mu.Unlock()

	return err
}

func (m *ManagedControl) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.closed
}

func (m *ManagedControl) claimConnection() (*Connection, *Connection, chan struct{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, nil, nil, ErrClosed
	}

	if m.conn != nil && m.conn.closedError() == nil {
		return m.conn, nil, nil, nil
	}

	if m.attachDone != nil {
		return nil, nil, m.attachDone, nil
	}

	m.attachDone = make(chan struct{})

	return nil, m.conn, nil, nil
}

func (m *ManagedControl) finishAttach() {
	m.mu.Lock()
	done := m.attachDone
	m.attachDone = nil
	m.mu.Unlock()

	if done != nil {
		close(done)
	}
}

func (m *ManagedControl) replaceConnection(
	ctx context.Context,
	old *Connection,
) (*Connection, error) {
	defer m.finishAttach()

	if old != nil {
		if closeErr := old.Close(); errors.Is(closeErr, ErrShutdownIncomplete) {
			return nil, opError("ManagedControl.Connection", closeErr)
		}

		m.mu.Lock()
		if m.conn == old {
			m.conn = nil
		}

		closed := m.closed
		m.mu.Unlock()

		if closed {
			return nil, opError("ManagedControl.Connection", ErrClosed)
		}
	}

	conn, err := m.attach(ctx)
	if err != nil {
		return nil, opError("ManagedControl.Connection", err)
	}

	m.mu.Lock()
	m.conn = conn
	closed := m.closed
	m.mu.Unlock()

	if closed {
		return nil, opError("ManagedControl.Connection", ErrClosed)
	}

	return conn, nil
}

func (m *ManagedControl) subprocessServer() (*Server, *Connection, error) {
	if m == nil || m.server == nil {
		return nil, nil, ErrInvalidHandle
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, nil, ErrClosed
	}

	if m.conn != nil && m.conn.closedError() == nil {
		return m.conn.SubprocessServer(), m.conn, nil
	}

	return m.server, nil, nil
}

func (m *ManagedControl) readSubprocess(
	ctx context.Context,
	request ReadRequest,
) (ReadResult, error) {
	sub, conn, err := m.subprocessServer()
	if err != nil {
		return ReadResult{}, opError("ManagedControl.Read", err)
	}

	res, err := sub.Read(ctx, request)
	if err == nil || conn == nil || !errors.Is(err, ErrClosed) ||
		!conn.exitedCleanly() || m.isClosed() || outcomeOf(err).Effect != EffectNotSent {
		return res, err
	}

	reConn, reErr := m.Connection(ctx)
	if reErr != nil {
		return ReadResult{}, opError("ManagedControl.Read", reErr)
	}

	return reConn.SubprocessServer().Read(ctx, request)
}

func (m *ManagedControl) readControl(
	ctx context.Context,
	request ReadRequest,
) (ReadResult, error) {
	conn, err := m.Connection(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) && !m.isClosed() {
			return m.server.Read(ctx, request)
		}

		return ReadResult{}, opError("ManagedControl.Read", err)
	}

	res, err := conn.Server().Read(ctx, request)
	if err == nil || !errors.Is(err, ErrClosed) || !conn.exitedCleanly() || m.isClosed() {
		return res, err
	}

	reConn, reErr := m.Connection(ctx)
	if reErr != nil {
		if errors.Is(reErr, ErrNotFound) && !m.isClosed() {
			return m.server.Read(ctx, request)
		}

		return ReadResult{}, opError("ManagedControl.Read", reErr)
	}

	return reConn.Server().Read(ctx, request)
}

func (m *ManagedControl) startupContext(ctx context.Context) (context.Context, func()) {
	startCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})

	go func() {
		select {
		case <-m.closeCh:
			cancel(ErrClosed)
		case <-startCtx.Done():
		}

		close(done)
	}()

	return startCtx, func() {
		cancel(nil)
		<-done
	}
}

func (m *ManagedControl) attach(ctx context.Context) (*Connection, error) {
	startCtx, stop := m.startupContext(ctx)
	defer stop()

	// The connection outlives the caller's request context; Close owns termination.
	lifeCtx := context.WithoutCancel(ctx)

	if m.opts.PreferredSession != "" {
		conn, err := m.openWithin(lifeCtx, startCtx, m.opts.PreferredSession)
		if err == nil {
			return conn, nil
		}

		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}

	sessions, err := m.server.Sessions(startCtx)
	if err != nil {
		return nil, m.normalizeAttachError(startCtx, err)
	}

	if len(sessions) == 0 {
		return nil, ErrNotFound
	}

	var lastErr error

	for _, sess := range sessions {
		conn, err := m.openWithin(lifeCtx, startCtx, sess.ID)
		if err == nil {
			return conn, nil
		}

		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}

		lastErr = err
	}

	if lastErr != nil {
		return nil, lastErr
	}

	return nil, ErrNotFound
}

func (m *ManagedControl) openWithin(
	lifeCtx context.Context,
	startCtx context.Context,
	id SessionID,
) (*Connection, error) {
	if err := startCtx.Err(); err != nil {
		return nil, m.normalizeAttachError(startCtx, err)
	}

	conn, err := m.server.openControl(lifeCtx, startCtx, id, m.opts.Control)
	if err != nil {
		return nil, m.normalizeAttachError(startCtx, err)
	}

	return conn, nil
}

func (m *ManagedControl) normalizeAttachError(startCtx context.Context, err error) error {
	if errors.Is(context.Cause(startCtx), ErrClosed) || m.isClosed() {
		return ErrClosed
	}

	return err
}
