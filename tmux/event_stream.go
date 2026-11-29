package tmux

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

const (
	defaultMaxEventBytes = 4 << 20
	defaultMaxEventCount = 256
)

// OverflowPolicy controls how an [EventStream] handles buffer overflow.
const (
	// OverflowPolicyFail releases reservations and terminates the stream with [ErrEventsLost].
	OverflowPolicyFail OverflowPolicy = iota
)

// OverflowPolicy defines the action taken when an event stream buffer overflows.
type OverflowPolicy uint8

// EventOptions configures capacity and overflow policy for an [EventStream].
//
//exhaustruct:optional
type EventOptions struct {
	// MaxBytes is the memory quota in bytes reserved upfront for this stream's queue.
	// Zero uses the default quota.
	MaxBytes int64

	// MaxCount bounds the maximum number of buffered events. Zero uses the default limit.
	MaxCount int

	// Overflow determines behavior when capacity limits are exceeded.
	Overflow OverflowPolicy
}

// EventStream delivers an asynchronous stream of tmux notifications to a single reader.
// Canceling an individual [EventStream.Next] call leaves queued events intact for subsequent reads.
type EventStream struct {
	conn *Connection
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	queue []Event
	//exhaustruct:optional
	bytes    int64
	maxBytes int64
	maxCount int
	lifetime context.Context //nolint:containedctx // Events binds the stream to its caller's context
	done     chan struct{}
	drained  chan struct{}
	wake     chan struct{}
	//exhaustruct:optional
	terminal error
	//exhaustruct:optional
	releaseOnce sync.Once
	//exhaustruct:optional
	drainedOnce sync.Once
	//exhaustruct:optional
	reading atomic.Bool
}

// Events creates a new [EventStream] with upfront reserved byte capacity.
// Its context owns the stream's lifetime; canceling ctx closes the stream with ctx.Err().
// Closing an individual stream releases its reservation and never affects other streams or the connection.
func (c *Connection) Events(ctx context.Context, opts EventOptions) (*EventStream, error) {
	if ctx == nil {
		return nil, opError("Connection.Events", invalid("nil context"))
	}

	if err := ctx.Err(); err != nil {
		return nil, opError("Connection.Events", err)
	}

	opts, err := normalizeEventOptions(opts)
	if err != nil {
		return nil, opError("Connection.Events", err)
	}

	if c == nil || c.done == nil || c.streams == nil {
		return nil, opError("Connection.Events", ErrInvalidHandle)
	}

	c.mu.Lock()
	if c.closed {
		err := c.terminal
		c.mu.Unlock()

		return nil, opError("Connection.Events", errors.Join(ErrClosed, err))
	}

	if err := c.checkStreamCapacity(opts.MaxBytes); err != nil {
		c.mu.Unlock()
		return nil, opError("Connection.Events", err)
	}

	s := newEventStream(ctx, c, opts.MaxBytes, opts.MaxCount)
	c.streams[s] = struct{}{}
	c.eventReserved += opts.MaxBytes

	go c.superviseStream(ctx, s)
	c.mu.Unlock()

	return s, nil
}

func (c *Connection) superviseStream(ctx context.Context, s *EventStream) {
	select {
	case <-ctx.Done():
		s.finish(ctx.Err(), true)

		return
	case <-s.done:
	case <-c.stopCh:
		// Only an explicit Connection.Close discards events queued before the stop.
		c.mu.Lock()
		normal := c.normal
		c.mu.Unlock()
		s.finish(c.closedError(), normal)
	}

	// A draining stream stays owned by its lifetime until the reader empties it.
	select {
	case <-ctx.Done():
		s.finish(ctx.Err(), true)
	case <-s.drained:
	}
}

// Next blocks until the next [Event] is available, the stream closes, or ctx expires.
//
// When the connection ends on its own (tmux exit, EOF, or a protocol error),
// Next delivers the events queued before the end, then the terminal error.
// Closing the stream or the connection, or ending the stream's lifetime context,
// discards those events.
// Only one reader may call Next at a time. If ctx expires, Next returns ctx.Err()
// while keeping unread events queued safely for subsequent calls.
// Returns [io.EOF] when the stream is closed via [EventStream.Close].
func (s *EventStream) Next(ctx context.Context) (Event, error) {
	if s == nil || s.done == nil {
		return nil, ErrInvalidHandle
	}

	if ctx == nil {
		return nil, invalid("nil context")
	}

	if !s.reading.CompareAndSwap(false, true) {
		return nil, ErrConcurrentRead
	}
	defer s.reading.Store(false)

	for {
		if err := s.lifetime.Err(); err != nil {
			s.finish(err, true)
		}

		if event, ok, err := s.dequeue(ctx); ok {
			return event, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err() //nolint:wrapcheck // context cancellation is intentionally returned unwrapped
		case <-s.done:
		case <-s.wake:
		}
	}
}

// Close terminates this event stream and releases its byte capacity reservation.
// Future calls to [EventStream.Next] return [io.EOF]. Does not close the underlying [Connection].
func (s *EventStream) Close() error {
	if s == nil || s.done == nil {
		return ErrInvalidHandle
	}

	s.finish(io.EOF, true)

	return nil
}

func (s *EventStream) dequeue(ctx context.Context) (Event, bool, error) {
	s.mu.Lock()
	if s.terminal != nil && len(s.queue) == 0 {
		err := s.terminal
		s.mu.Unlock()

		return nil, true, err
	}

	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, true, err //nolint:wrapcheck // context cancellation is intentionally returned unwrapped
	}

	if len(s.queue) == 0 {
		s.mu.Unlock()
		return nil, false, nil
	}

	event := s.queue[0]
	s.bytes -= event.eventBytes()
	copy(s.queue, s.queue[1:])
	s.queue[len(s.queue)-1] = nil
	s.queue = s.queue[:len(s.queue)-1]
	drained := s.terminal != nil && len(s.queue) == 0
	s.mu.Unlock()

	if drained {
		s.markDrained()
	}

	return event, true, nil
}

func (c *Connection) checkStreamCapacity(maxBytes int64) error {
	if len(c.streams) >= c.opts.MaxStreams || maxBytes > c.opts.EventBytes-c.eventReserved {
		return ErrResourceLimit
	}

	return nil
}

func newEventStream(
	lifetime context.Context,
	conn *Connection,
	maxBytes int64,
	maxCount int,
) *EventStream {
	return &EventStream{
		conn:     conn,
		lifetime: lifetime,
		maxBytes: maxBytes,
		maxCount: maxCount,
		done:     make(chan struct{}),
		drained:  make(chan struct{}),
		wake:     make(chan struct{}, 1),
	}
}

func normalizeEventOptions(opts EventOptions) (EventOptions, error) {
	if opts.MaxBytes < 0 || opts.MaxCount < 0 || opts.Overflow != OverflowPolicyFail {
		return opts, invalid("event options")
	}

	if opts.MaxBytes == 0 {
		opts.MaxBytes = defaultMaxEventBytes
	}

	if opts.MaxCount == 0 {
		opts.MaxCount = defaultMaxEventCount
	}

	if opts.MaxBytes > 1<<40 || opts.MaxCount > 1<<20 {
		return opts, invalid("event limits")
	}

	return opts, nil
}

func (s *EventStream) release() {
	s.releaseOnce.Do(func() {
		if s.conn != nil {
			s.conn.mu.Lock()
			if _, ok := s.conn.streams[s]; ok {
				delete(s.conn.streams, s)
				s.conn.eventReserved -= s.maxBytes
			}
			s.conn.mu.Unlock()
		}
	})
}

func (s *EventStream) finish(err error, discard bool) {
	if err == nil {
		err = io.EOF
	}

	s.mu.Lock()

	first := s.terminal == nil
	if first {
		s.terminal = err
	}

	if discard {
		clear(s.queue)
		s.queue = nil
		s.bytes = 0
	}

	drained := len(s.queue) == 0
	s.mu.Unlock()

	if first {
		s.release()
		close(s.done)
	}

	if drained {
		s.markDrained()
	}
}

func (s *EventStream) markDrained() {
	s.drainedOnce.Do(func() { close(s.drained) })
}

func (s *EventStream) push(e Event) {
	n := e.eventBytes()

	s.mu.Lock()
	if s.terminal != nil {
		s.mu.Unlock()
		return
	}

	if len(s.queue) >= s.maxCount || n > s.maxBytes-s.bytes {
		s.mu.Unlock()
		s.finish(ErrEventsLost, true)

		return
	}

	s.queue = append(s.queue, e.cloneEvent())
	s.bytes += n
	s.mu.Unlock()

	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (c *Connection) publish(e Event) {
	c.mu.Lock()
	if output, ok := e.(PaneOutputEvent); ok {
		enabled, configured := c.outputPanes[output.PaneID]
		if (configured && !enabled) || (!configured && c.selectiveOutput) {
			c.mu.Unlock()
			return
		}
	}

	streams := make([]*EventStream, 0, len(c.streams))
	for s := range c.streams {
		streams = append(streams, s)
	}
	c.mu.Unlock()

	for _, s := range streams {
		s.push(e)
	}
}
