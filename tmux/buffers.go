package tmux

import (
	"context"
	"time"

	"github.com/zigai/gotmux/internal/wire"
)

// BufferRef identifies a tmux paste buffer by explicit name or automatic recent stack.
// Unlike [Session] handles, names are endpoint-relative and mutable.
type (
	BufferRef struct {
		name      string
		automatic bool
		valid     bool
	}

	// BufferInfo captures a point-in-time metadata snapshot of a paste buffer.
	BufferInfo struct {
		rawRecord

		// Name is the buffer name (e.g. "buffer0" or a custom name).
		Name string

		// Size is the length of the buffer content in bytes (#{buffer_size}).
		Size int

		// Created is the timestamp when the buffer was populated (#{buffer_created}).
		Created Value[time.Time]

		server       *Server
		origin       ServerIdentity
		originalName string
	}

	// SetBufferOptions configures creating or modifying a paste buffer.
	//
	//exhaustruct:optional
	SetBufferOptions struct {
		// Append appends data to an existing buffer rather than overwriting it (-a flag).
		Append bool
	}

	// PasteOptions configures how a buffer's content is pasted into a target pane.
	//
	//exhaustruct:optional
	PasteOptions struct {
		// Buffer specifies the buffer name to paste from (-b flag).
		// If empty, the top automatic buffer is used; explicitly named buffers are excluded.
		Buffer string

		// Delete deletes the buffer immediately after pasting (-d flag).
		Delete bool

		// BracketedPaste wraps pasted text in bracketed paste escape sequences (-p flag).
		BracketedPaste bool

		// ReplaceEscapes prevents replacing LF with CR when pasting (-r flag).
		ReplaceEscapes bool

		// StripNewlines replaces every newline with an empty string when pasting (-s "").
		StripNewlines bool

		// Separator specifies an optional delimiter between lines (-s flag).
		Separator string
	}
)

// NamedBuffer creates a [BufferRef] targeting an explicitly named paste buffer.
func NamedBuffer(name string) (BufferRef, error) {
	if !validNotificationName(name) {
		return BufferRef{name: "", automatic: false, valid: false}, invalid("buffer name")
	}

	return BufferRef{name: name, automatic: false, valid: true}, nil
}

// AutomaticBuffer creates a [BufferRef] targeting the top of the server's automatic
// paste-buffer stack. Explicitly named buffers are not part of this stack.
func AutomaticBuffer() BufferRef { return BufferRef{name: "", automatic: true, valid: true} }

// Name returns the explicit buffer name and true, or an empty string and false if this is
// an automatic buffer reference.
func (b BufferRef) Name() (string, bool) { return b.name, b.valid && !b.automatic }

func (b BufferRef) args() ([]string, error) {
	if !b.valid {
		return nil, ErrInvalidArgument
	}

	if b.automatic {
		return []string{}, nil
	}

	return []string{"-b", b.name}, nil
}

// Ref returns a [BufferRef] targeting this buffer by its observed name.
func (b BufferInfo) Ref() BufferRef {
	if b.server == nil || !b.origin.valid() {
		return BufferRef{name: "", automatic: false, valid: false}
	}

	v, _ := NamedBuffer(b.originalName)

	return v
}

// Buffers queries and returns point-in-time metadata for all paste buffers currently
// retained by the tmux server.
func (s *Server) Buffers(ctx context.Context) ([]BufferInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.Buffers", err)
	}
	defer op.close()

	info, sections, err := s.readRecords(
		opCtx,
		"Server.Buffers",
		op,
		[]readRequest{bufferListRequest()},
	)
	if err != nil {
		return nil, opError("Server.Buffers", err)
	}

	out, err := s.decodeBuffers("Server.Buffers", sections[0], info.Identity)
	if err != nil {
		return nil, err
	}

	return out, nil
}

func (s *Server) decodeBuffers(
	label string,
	rows []rawRecord,
	expected ServerIdentity,
) ([]BufferInfo, error) {
	const (
		idxBufferName = iota
		idxBufferSize
		idxBufferCreated
	)

	out := make([]BufferInfo, 0, len(rows))

	for _, rec := range rows {
		d, id := s.decoderForRecord(rec, "buffer", &expected)
		name := d.at(idxBufferName, "buffer_name")
		size := d.nonnegativeAt(idxBufferSize, "buffer_size")

		created := UnsupportedValue[time.Time]()
		if d.at(idxBufferCreated, "buffer_created") != "" {
			created = PresentValue(d.timestampAt(idxBufferCreated, "buffer_created"))
		}

		v := BufferInfo{
			rawRecord:    rec,
			Name:         name,
			Size:         size,
			Created:      created,
			server:       s,
			origin:       id,
			originalName: name,
		}

		if name == "" {
			d.err = ErrProtocol
		}

		if d.err != nil {
			return nil, afterError(label, d.err)
		}

		out = append(out, v)
	}

	return out, nil
}

func (s *Server) bufferOperation(
	ctx context.Context,
	label string,
	name string,
	b BufferRef,
	extra []string,
	input []byte,
	output bool,
) (Result, error) {
	args, err := b.args()
	if err != nil {
		return failedResult(), opError(label, err)
	}

	args = append(args, extra...)

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return failedResult(), opError(label, err)
	}
	defer op.close()

	if int64(len(input)) > op.input {
		return failedResult(), opError(label, ErrInputLimit)
	}

	p := emptyPlan(command(name, args...))

	var g *guard

	if output {
		if _, err := s.verifiedInfo(opCtx, op); err != nil {
			return failedResult(), opError(label, err)
		}

		p.mode = replyRaw
	} else {
		g = s.serverGuard()
	}

	r, err := s.execute(opCtx, op, p, g, input)

	return r, opError(label, err)
}

// WriteBuffer loads binary data into the target paste buffer via stdin.
// Rejects zero-length data with [ErrUnsupported] because tmux treats empty stdin as a no-op.
// Over control mode, binary writes must use [Connection.SubprocessServer].
func (s *Server) WriteBuffer(ctx context.Context, b BufferRef, data []byte) error {
	if len(data) == 0 {
		return opError(
			"Server.WriteBuffer",
			unsupported("zero-length buffer replacement is not representable in stock tmux"),
		)
	}

	_, err := s.bufferOperation(
		ctx,
		"Server.WriteBuffer",
		"load-buffer",
		b,
		[]string{"--", "-"},
		data,
		false,
	)

	return err
}

// ReadBuffer reads and returns the complete raw byte contents of the target buffer.
func (s *Server) ReadBuffer(ctx context.Context, b BufferRef) ([]byte, error) {
	r, err := s.bufferOperation(ctx, "Server.ReadBuffer", "show-buffer", b, nil, nil, true)
	return r.Stdout, err
}

// DeleteBuffer deletes the specified paste buffer from tmux's buffer stack.
func (s *Server) DeleteBuffer(ctx context.Context, b BufferRef) error {
	_, err := s.bufferOperation(ctx, "Server.DeleteBuffer", "delete-buffer", b, nil, nil, false)
	return err
}

// RenameBuffer renames a paste buffer from oldName to newName.
func (s *Server) RenameBuffer(ctx context.Context, oldName string, newName string) error {
	if !validNotificationName(oldName) {
		return opError("Server.RenameBuffer", invalid("old buffer name"))
	}

	if !validNotificationName(newName) {
		return opError("Server.RenameBuffer", invalid("new buffer name"))
	}

	return s.endpointAction(ctx, "Server.RenameBuffer", "set-buffer", "-b", oldName, "-n", newName)
}

// SetBuffer sets the contents of the named paste buffer to data, overwriting any existing buffer.
func (s *Server) SetBuffer(ctx context.Context, name string, data []byte) error {
	return s.SetBufferWith(ctx, name, data, SetBufferOptions{})
}

// SetBufferWith sets the contents of the named paste buffer to data according to opts.
func (s *Server) SetBufferWith(
	ctx context.Context,
	name string,
	data []byte,
	opts SetBufferOptions,
) error {
	if !validNotificationName(name) {
		return opError("Server.SetBuffer", invalid("buffer name"))
	}

	if !wire.ValidString(string(data)) {
		return opError("Server.SetBuffer", invalid("buffer data"))
	}

	if !opts.Append && len(data) == 0 {
		return opError(
			"Server.SetBuffer",
			unsupported("zero-length buffer replacement is not representable in stock tmux"),
		)
	}

	if opts.Append && len(data) == 0 {
		return nil
	}

	var args []string

	if opts.Append {
		args = append(args, "-a")
	}

	args = append(args, "-b", name, "--", string(data))

	return s.endpointAction(ctx, "Server.SetBuffer", "set-buffer", args...)
}

// LoadBufferFile loads the contents of a filesystem file into the target buffer.
func (s *Server) LoadBufferFile(ctx context.Context, b BufferRef, path string) error {
	if path == "" || path == "-" || !wire.ValidString(path) {
		return opError("Server.LoadBufferFile", invalid("path"))
	}

	path = s.resolvePath(path)

	_, err := s.bufferOperation(
		ctx,
		"Server.LoadBufferFile",
		"load-buffer",
		b,
		[]string{"--", wire.LiteralFormat(path)},
		nil,
		false,
	)

	return err
}

// SaveBufferFile writes the contents of the target buffer to a filesystem file,
// optionally appending if appendFile is true.
func (s *Server) SaveBufferFile(
	ctx context.Context,
	b BufferRef,
	path string,
	appendFile bool,
) error {
	if path == "" || path == "-" || !wire.ValidString(path) {
		return opError("Server.SaveBufferFile", invalid("path"))
	}

	path = s.resolvePath(path)

	args := []string{}
	if appendFile {
		args = append(args, "-a")
	}

	args = append(args, "--", wire.LiteralFormat(path))
	_, err := s.bufferOperation(ctx, "Server.SaveBufferFile", "save-buffer", b, args, nil, false)

	return err
}

func pasteSeparator(opts PasteOptions) (string, bool, error) {
	if opts.ReplaceEscapes && (opts.StripNewlines || opts.Separator != "") {
		return "", false, invalid("separator and raw newlines conflict")
	}

	if opts.StripNewlines && opts.Separator != "" {
		return "", false, invalid("separator and strip newlines conflict")
	}

	if opts.StripNewlines {
		return "", true, nil
	}

	if opts.Separator != "" {
		if !wire.ValidString(opts.Separator) {
			return "", false, invalid("separator")
		}

		return opts.Separator, true, nil
	}

	return "", false, nil
}

func pasteFlags(opts PasteOptions) ([]string, error) {
	sep, hasSep, err := pasteSeparator(opts)
	if err != nil {
		return nil, err
	}

	var flags []string

	if opts.ReplaceEscapes {
		flags = append(flags, "-r")
	}

	if opts.BracketedPaste {
		flags = append(flags, "-p")
	}

	if opts.Delete {
		flags = append(flags, "-d")
	}

	if hasSep {
		flags = append(flags, "-s", sep)
	}

	return flags, nil
}

// PasteBuffer pastes the contents of the target buffer into this pane according to opts.
func (p Pane) PasteBuffer(ctx context.Context, b BufferRef, opts PasteOptions) error {
	args, err := b.args()
	if err != nil {
		return opError("Pane.PasteBuffer", err)
	}

	flags, err := pasteFlags(opts)
	if err != nil {
		return opError("Pane.PasteBuffer", err)
	}

	args = append(args, "-t", p.h.id)
	args = append(args, flags...)

	return p.h.act(ctx, "Pane.PasteBuffer", "paste-buffer", args...)
}

// Paste pastes the top automatic buffer into this pane using default options.
func (p Pane) Paste(ctx context.Context) error {
	return p.PasteWith(ctx, PasteOptions{})
}

// PasteWith pastes buffer contents into this pane according to opts.
func (p Pane) PasteWith(ctx context.Context, opts PasteOptions) error {
	if opts.Buffer != "" && !validNotificationName(opts.Buffer) {
		return opError("Pane.Paste", invalid("buffer name"))
	}

	flags, err := pasteFlags(opts)
	if err != nil {
		return opError("Pane.Paste", err)
	}

	args := []string{"-t", p.h.id}
	args = append(args, flags...)

	if opts.Buffer != "" {
		args = append(args, "-b", opts.Buffer)
	}

	return p.h.act(ctx, "Pane.Paste", "paste-buffer", args...)
}
