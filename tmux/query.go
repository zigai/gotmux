package tmux

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

const retryBackoff = 5 * time.Millisecond

// Format is an explicit tmux format expression string (such as "#{pane_id}").
type Format string

// QueryOptions configures server-side filtering and extra field extraction for queries.
//
//exhaustruct:optional
type QueryOptions struct {
	// Filter is a tmux format condition passed via -f. If empty, all matches are returned.
	Filter Format

	// ExtraFields specifies additional format variable names captured into [rawRecord.Raw].
	ExtraFields []string
}

type RecordQuery struct {
	Kind   ObjectKind
	Fields []string
	Filter Format
}

type RecordSet struct {
	Identity ServerIdentity
	Version  Version
	Rows     []map[string]string
}

func (s *Server) QueryRecords(ctx context.Context, query RecordQuery) (RecordSet, error) {
	const label = "Server.QueryRecords"

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return RecordSet{}, opError(label, err)
	}
	defer op.close()

	req, err := recordQueryRequest(query)
	if err != nil {
		return RecordSet{}, opError(label, err)
	}

	info, rows, err := s.readRecords(opCtx, label, op, []readRequest{req})
	if err != nil {
		return RecordSet{}, opError(label, err)
	}

	outRows := make([]map[string]string, len(rows[0]))
	for i, rec := range rows[0] {
		outRows[i] = rec.toMap()
	}

	return RecordSet{Identity: info.Identity, Version: info.Version, Rows: outRows}, nil
}

func queryFields(base []string, extra []string) ([]string, error) {
	if len(extra) > wire.MaxRecordFields {
		return nil, invalid("field count")
	}

	out := make([]string, len(base), len(base)+len(extra))
	copy(out, base)

	seen := make(map[string]bool, len(base)+len(extra))
	for _, s := range out {
		seen[s] = true
	}

	for _, f := range extra {
		if !validFormatName(f) {
			return nil, invalid("format field name")
		}

		if seen[f] {
			continue
		}

		seen[f] = true
		out = append(out, f)
	}

	if len(out) > wire.MaxRecordFields {
		return nil, invalid("field count")
	}

	return out, nil
}

func validFormatName(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		b := s[i]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '_' &&
			b != '-' &&
			b != '@' {
			return false
		}
	}

	return true
}

// numericID parses the numeric portion of a decoder-validated tmux ID (e.g. $1, @2, %3).
func numericID(s string) uint64 {
	n, _ := strconv.ParseUint(s[1:], 10, 32)

	return n
}

// Probe verifies communication with the tmux daemon on this server's endpoint and returns
// its verified runtime identity ([ServerIdentity]) and reported [Version].
//
// Unlike [Server.Version], Probe requires an active running daemon and fails with [ErrNoServer]
// if no daemon is listening. It does NOT start a daemon automatically.
func (s *Server) Probe(ctx context.Context) (ServerInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return ServerInfo{}, opError("Server.Probe", err)
	}
	defer op.close()

	v, err := s.probe(opCtx, op)

	return v, opError("Server.Probe", err)
}

// Info queries the tmux daemon on this server's endpoint and returns point-in-time
// metadata ([ServerInfo]), matching the Info accessor contract across all handles.
// It is equivalent to [Server.Probe].
func (s *Server) Info(ctx context.Context) (ServerInfo, error) {
	return s.Probe(ctx)
}

func (s *Server) probe(ctx context.Context, op *operation) (ServerInfo, error) {
	wrapErr := func(err error) (ServerInfo, error) {
		return ServerInfo{}, &discoveryError{Err: err}
	}

	fields := schema.Identity
	p := recordsPlan(command("display-message", "-p", wire.RecordFormat(fields)))

	r, err := s.execute(ctx, op, p, nil, nil)
	if err != nil {
		return wrapErr(err)
	}

	rows, err := parseRawRows(r.Stdout, fields, "server")
	if err != nil {
		return wrapErr(afterError("Server.Probe", err))
	}

	if len(rows) != 1 {
		return wrapErr(
			afterError("Server.Probe", decodeError("server", "record count", wire.ErrRecord)),
		)
	}

	info, err := s.serverInfoRecord(rows[0])
	if err != nil {
		return wrapErr(err)
	}

	return info, nil
}

func listCommandAndArgs(kind ObjectKind, target string) (string, []string, error) {
	switch kind {
	case ObjectKindSession:
		return "list-sessions", nil, nil
	case ObjectKindWindow:
		if target == "" {
			return "list-windows", []string{"-a"}, nil
		}

		return "list-windows", nil, nil
	case ObjectKindPane:
		if target == "" {
			return "list-panes", []string{"-a"}, nil
		}

		return "list-panes", nil, nil
	case ObjectKindClient:
		return "list-clients", nil, nil
	case ObjectKindWindowLink:
		return "", nil, invalid("object kind")
	default:
		return "", nil, invalid("object kind")
	}
}

func (s *Server) parseOrRetry(
	ctx context.Context,
	op *operation,
	p plan,
	g *guard,
	r Result,
	fields []string,
	kind string,
) ([]rawRecord, error) {
	rows, err := parseRawRows(r.Stdout, fields, kind)
	if err == nil || !errors.Is(err, wire.ErrRecord) {
		return rows, err
	}

	time.Sleep(retryBackoff)

	retried, retryErr := s.execute(ctx, op, p, g, nil)
	if retryErr != nil {
		return nil, err
	}

	retriedRows, parseErr := parseRawRows(retried.Stdout, fields, kind)
	if parseErr != nil {
		return nil, err
	}

	return retriedRows, nil
}

func (s *Server) listRaw(
	ctx context.Context,
	label string,
	op *operation,
	kind ObjectKind,
	expected ServerIdentity,
	opts QueryOptions,
	target string,
	scope ...string,
) ([]rawRecord, error) {
	req, err := listRequest(kind, opts, target, scope...)
	if err != nil {
		return nil, err
	}

	p := plan{nodes: []wireNode{req.node}, mode: replyRecords, allowStart: false}

	var g *guard
	if expected.valid() {
		g = newGuard(expected)
	}

	r, err := s.execute(ctx, op, p, g, nil)
	if err != nil {
		return nil, err
	}

	rows, err := s.parseOrRetry(ctx, op, p, g, r, req.fields, string(kind))
	if err != nil {
		return nil, afterError(label, err)
	}

	return rows, nil
}

// Sessions queries all active sessions on the daemon, returning their point-in-time
// metadata sorted by numeric session ID.
func (s *Server) Sessions(ctx context.Context) ([]SessionInfo, error) {
	return s.SessionsWith(ctx, QueryOptions{})
}

// SessionsWith queries sessions matching the specified [QueryOptions] filter and extracts
// any additional requested format fields into [rawRecord.Raw].
func (s *Server) SessionsWith(ctx context.Context, opts QueryOptions) ([]SessionInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.Sessions", err)
	}
	defer op.close()

	req, err := serverListRequest(ObjectKindSession, opts)
	if err != nil {
		return nil, opError("Server.Sessions", err)
	}

	info, rows, err := s.readRecords(opCtx, "Server.Sessions", op, []readRequest{req})
	if err != nil {
		return nil, opError("Server.Sessions", err)
	}

	out, err := s.decodeSessions("Server.Sessions", rows[0], info.Identity)

	return out, opError("Server.Sessions", err)
}

func (s *Server) sessions(
	ctx context.Context,
	label string,
	op *operation,
	id ServerIdentity,
	opts QueryOptions,
) ([]SessionInfo, error) {
	rows, err := s.listRaw(ctx, label, op, ObjectKindSession, id, opts, "")
	if err != nil {
		return nil, err
	}

	return s.decodeSessions(label, rows, id)
}

func (s *Server) decodeSessions(
	label string,
	rows []rawRecord,
	id ServerIdentity,
) ([]SessionInfo, error) {
	out := make([]SessionInfo, 0, len(rows))
	for _, rec := range rows {
		v, err := s.decodeSessionRecord(rec, &id)
		if err != nil {
			return nil, afterError(label, err)
		}

		out = append(out, v)
	}

	sort.Slice(
		out,
		func(i, j int) bool { return numericID(string(out[i].ID)) < numericID(string(out[j].ID)) },
	)

	return out, nil
}

// Windows queries all windows across all sessions on the daemon, returning deduplicated
// window metadata sorted by numeric window ID.
//
// In tmux, "list-windows -a" emits one record per window link slot: if window @1 is linked
// into three sessions, tmux outputs three lines. Windows deduplicates by [WindowID] so each
// shared window is returned exactly once. To inspect per-session links, use [Session.Windows]
// or [Window.Links].
func (s *Server) Windows(ctx context.Context) ([]WindowInfo, error) {
	return s.WindowsWith(ctx, QueryOptions{})
}

// WindowsWith applies a format filter and fetches additional fields.
func (s *Server) WindowsWith(ctx context.Context, opts QueryOptions) ([]WindowInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.Windows", err)
	}
	defer op.close()

	req, err := serverListRequest(ObjectKindWindow, opts)
	if err != nil {
		return nil, opError("Server.Windows", err)
	}

	info, rows, err := s.readRecords(opCtx, "Server.Windows", op, []readRequest{req})
	if err != nil {
		return nil, opError("Server.Windows", err)
	}

	out, _, err := s.decodeWindows("Server.Windows", rows[0], info.Identity)

	return out, opError("Server.Windows", err)
}

func (s *Server) windows(
	ctx context.Context,
	label string,
	op *operation,
	id ServerIdentity,
	target string,
) ([]WindowInfo, []WindowLinkInfo, error) {
	return s.windowsWith(ctx, label, op, id, QueryOptions{}, target)
}

func (s *Server) windowsWith(
	ctx context.Context,
	label string,
	op *operation,
	id ServerIdentity,
	opts QueryOptions,
	target string,
) ([]WindowInfo, []WindowLinkInfo, error) {
	rows, err := s.listRaw(ctx, label, op, ObjectKindWindow, id, opts, target)
	if err != nil {
		return nil, nil, err
	}

	return s.decodeWindows(label, rows, id)
}

func (s *Server) decodeWindows(
	label string,
	rows []rawRecord,
	id ServerIdentity,
) ([]WindowInfo, []WindowLinkInfo, error) {
	out := make([]WindowInfo, 0, len(rows))
	links := make([]WindowLinkInfo, 0, len(rows))
	seen := map[WindowID]bool{}

	for _, rec := range rows {
		v, l, err := s.decodeWindowRecord(rec, &id)
		if err != nil {
			return nil, nil, afterError(label, err)
		}

		if !seen[v.ID] {
			out = append(out, v)
			seen[v.ID] = true
		}

		links = append(links, l)
	}

	sort.Slice(
		out,
		func(i, j int) bool { return numericID(string(out[i].ID)) < numericID(string(out[j].ID)) },
	)
	sort.Slice(links, func(i, j int) bool {
		if links[i].SessionID == links[j].SessionID {
			return links[i].Index < links[j].Index
		}

		return numericID(string(links[i].SessionID)) < numericID(string(links[j].SessionID))
	})

	return out, links, nil
}

// Panes queries all panes across all windows on the daemon, returning their point-in-time
// metadata sorted by numeric pane ID.
func (s *Server) Panes(ctx context.Context) ([]PaneInfo, error) {
	return s.PanesWith(ctx, QueryOptions{})
}

// PanesWith queries panes matching the specified [QueryOptions] filter and extracts any
// additional requested format fields into [rawRecord.Raw].
func (s *Server) PanesWith(ctx context.Context, opts QueryOptions) ([]PaneInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.Panes", err)
	}
	defer op.close()

	req, err := serverListRequest(ObjectKindPane, opts)
	if err != nil {
		return nil, opError("Server.Panes", err)
	}

	info, rows, err := s.readRecords(opCtx, "Server.Panes", op, []readRequest{req})
	if err != nil {
		return nil, opError("Server.Panes", err)
	}

	out, err := s.decodePanes("Server.Panes", rows[0], info.Identity)

	return out, opError("Server.Panes", err)
}

func (s *Server) panes(
	ctx context.Context,
	label string,
	op *operation,
	id ServerIdentity,
	opts QueryOptions,
	target string,
	scope ...string,
) ([]PaneInfo, error) {
	rows, err := s.listRaw(ctx, label, op, ObjectKindPane, id, opts, target, scope...)
	if err != nil {
		return nil, err
	}

	return s.decodePanes(label, rows, id)
}

func (s *Server) decodePanes(
	label string,
	rows []rawRecord,
	id ServerIdentity,
) ([]PaneInfo, error) {
	out := make([]PaneInfo, 0, len(rows))

	seen := make(map[PaneID]bool, len(rows))
	for _, rec := range rows {
		v, err := s.decodePaneRecord(rec, &id)
		if err != nil {
			return nil, afterError(label, err)
		}

		// list-panes -a and -s repeat panes for windows linked into multiple sessions.
		if !seen[v.ID] {
			seen[v.ID] = true
			out = append(out, v)
		}
	}

	sort.Slice(
		out,
		func(i, j int) bool { return numericID(string(out[i].ID)) < numericID(string(out[j].ID)) },
	)

	return out, nil
}

// Clients queries all client terminals currently connected to the daemon, returning
// their point-in-time metadata sorted by client terminal name.
func (s *Server) Clients(ctx context.Context) ([]ClientInfo, error) {
	return s.ClientsWith(ctx, QueryOptions{})
}

// ClientsWith applies a format filter and fetches additional fields.
func (s *Server) ClientsWith(ctx context.Context, opts QueryOptions) ([]ClientInfo, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.Clients", err)
	}
	defer op.close()

	req, err := serverListRequest(ObjectKindClient, opts)
	if err != nil {
		return nil, opError("Server.Clients", err)
	}

	info, rows, err := s.readRecords(opCtx, "Server.Clients", op, []readRequest{req})
	if err != nil {
		return nil, opError("Server.Clients", err)
	}

	out, err := s.decodeClients("Server.Clients", rows[0], info.Identity)

	return out, opError("Server.Clients", err)
}

func (s *Server) decodeClients(
	label string,
	rows []rawRecord,
	id ServerIdentity,
) ([]ClientInfo, error) {
	out := make([]ClientInfo, 0, len(rows))
	for _, rec := range rows {
		v, err := s.decodeClientRecord(rec, &id)
		if err != nil {
			return nil, afterError(label, err)
		}

		out = append(out, v)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	return out, nil
}

func (s *Server) lookup(
	ctx context.Context,
	label string,
	kind ObjectKind,
	id string,
) (rawRecord, error) {
	if kind == ObjectKindSession && !SessionID(id).Valid() ||
		kind == ObjectKindWindow && !WindowID(id).Valid() ||
		kind == ObjectKindPane && !PaneID(id).Valid() {
		return rawRecord{}, invalid("object ID")
	}

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return rawRecord{}, err
	}
	defer op.close()

	req, err := inspectRequest(kind, id, QueryOptions{})
	if err != nil {
		return rawRecord{}, err
	}

	_, rows, err := s.readRecords(opCtx, label, op, []readRequest{req})
	if err != nil {
		return rawRecord{}, err
	}

	return inspectedRow(label, kind, rows[0])
}

func (s *Server) inspect(
	ctx context.Context,
	label string,
	op *operation,
	kind ObjectKind,
	target string,
	g *guard,
	opts QueryOptions,
) (rawRecord, error) {
	req, err := inspectRequest(kind, target, opts)
	if err != nil {
		return rawRecord{}, err
	}

	p := plan{nodes: []wireNode{req.node}, mode: replyRecords, allowStart: false}

	r, err := s.execute(ctx, op, p, g, nil)
	if err != nil {
		return rawRecord{}, err
	}

	rows, err := s.parseOrRetry(ctx, op, p, g, r, req.fields, string(kind))
	if err != nil {
		return rawRecord{}, afterError(label, err)
	}

	return inspectedRow(label, kind, rows)
}

func inspectedRow(
	label string,
	kind ObjectKind,
	rows []rawRecord,
) (rawRecord, error) {
	if kind == ObjectKindClient && len(rows) == 0 {
		return rawRecord{}, opError(label, ErrNotFound)
	}

	if len(rows) != 1 {
		return rawRecord{}, afterError(
			label,
			decodeError(string(kind), "record count", wire.ErrRecord),
		)
	}

	// display-message succeeds with empty object fields when its target vanished.
	if kind == ObjectKindSession || kind == ObjectKindWindow || kind == ObjectKindPane {
		idVal, _ := rows[0].lookup(string(kind) + "_id")
		if idVal == "" {
			return rawRecord{}, opError(label, ErrNotFound)
		}
	}

	return rows[0], nil
}

// Session looks up a session by its canonical ID (e.g. "$0"), verifies that it exists
// on the daemon, and returns a [Session] handle retaining daemon origin provenance.
// Returns [ErrNotFound] if no session with that ID exists.
func (s *Server) Session(ctx context.Context, id SessionID) (Session, error) {
	rec, err := s.lookup(ctx, "Server.Session", ObjectKindSession, string(id))
	if err != nil {
		return Session{}, opError("Server.Session", err)
	}

	v, err := s.decodeSessionRecord(rec, nil)
	if err != nil {
		return Session{}, afterError("Server.Session", err)
	}

	if v.ID != id {
		return Session{}, afterError("Server.Session", decodeError("session", "ID", ErrProtocol))
	}

	return v.Handle(), nil
}

// Window looks up a window by ID and returns a verified [Window] handle with daemon provenance.
func (s *Server) Window(ctx context.Context, id WindowID) (Window, error) {
	rec, err := s.lookup(ctx, "Server.Window", ObjectKindWindow, string(id))
	if err != nil {
		return Window{}, opError("Server.Window", err)
	}

	v, _, err := s.decodeWindowRecord(rec, nil)
	if err != nil {
		return Window{}, afterError("Server.Window", err)
	}

	if v.ID != id {
		return Window{}, afterError("Server.Window", decodeError("window", "ID", ErrProtocol))
	}

	return v.Handle(), nil
}

// Pane looks up a pane by ID and returns a verified [Pane] handle with daemon provenance.
func (s *Server) Pane(ctx context.Context, id PaneID) (Pane, error) {
	rec, err := s.lookup(ctx, "Server.Pane", ObjectKindPane, string(id))
	if err != nil {
		return Pane{}, opError("Server.Pane", err)
	}

	v, err := s.decodePaneRecord(rec, nil)
	if err != nil {
		return Pane{}, afterError("Server.Pane", err)
	}

	if v.ID != id {
		return Pane{}, afterError("Server.Pane", decodeError("pane", "ID", ErrProtocol))
	}

	return v.Handle(), nil
}

// PaneHandle constructs a [Pane] handle for a known pane ID without performing a server round-trip.
// Syntax is validated (e.g. "%0"), while daemon provenance is deferred until an operation executes.
func (s *Server) PaneHandle(id PaneID) (Pane, error) {
	if s == nil || s.runner == nil {
		return Pane{}, opError("Server.PaneHandle", ErrInvalidHandle)
	}

	if !id.Valid() {
		return Pane{}, opError("Server.PaneHandle", invalid("pane ID"))
	}

	return Pane{h: s.unprobedHandle(string(id), ObjectKindPane)}, nil
}

// SessionHandle constructs a [Session] handle for a known session ID without performing a server round-trip.
func (s *Server) SessionHandle(id SessionID) (Session, error) {
	if s == nil || s.runner == nil {
		return Session{}, opError("Server.SessionHandle", ErrInvalidHandle)
	}

	if !id.Valid() {
		return Session{}, opError("Server.SessionHandle", invalid("session ID"))
	}

	return Session{h: s.unprobedHandle(string(id), ObjectKindSession)}, nil
}

// WindowHandle constructs a [Window] handle for a known window ID without performing a server round-trip.
func (s *Server) WindowHandle(id WindowID) (Window, error) {
	if s == nil || s.runner == nil {
		return Window{}, opError("Server.WindowHandle", ErrInvalidHandle)
	}

	if !id.Valid() {
		return Window{}, opError("Server.WindowHandle", invalid("window ID"))
	}

	return Window{h: s.unprobedHandle(string(id), ObjectKindWindow)}, nil
}

// ClientHandle constructs a [Client] handle for a known client terminal name without performing a server round-trip.
// Syntax is validated, while daemon provenance is deferred until an operation executes.
func (s *Server) ClientHandle(name ClientName) (Client, error) {
	if s == nil || s.runner == nil {
		return Client{}, opError("Server.ClientHandle", ErrInvalidHandle)
	}

	if !name.Valid() {
		return Client{}, opError("Server.ClientHandle", invalid("client name"))
	}

	return Client{h: s.unprobedHandle(string(name), ObjectKindClient)}, nil
}

// FindSession locates a session by its exact human-readable name, avoiding tmux's
// native prefix matching (e.g. "dev" matching "development").
// Returns [ErrNotFound] if missing, or [ErrAmbiguousTarget] if multiple sessions share the name.
func (s *Server) FindSession(ctx context.Context, exactName string) (Session, error) {
	if exactName == "" || !wire.ValidString(exactName) {
		return Session{}, opError("Server.FindSession", invalid("name"))
	}

	sessions, err := s.SessionsWith(
		ctx,
		QueryOptions{Filter: Format(eqFormat("session_name", exactName))},
	)
	if err != nil {
		return Session{}, opError("Server.FindSession", err)
	}

	var found Session

	for _, v := range sessions {
		if v.Name == exactName {
			if found.Valid() {
				return Session{}, opError("Server.FindSession", ErrAmbiguousTarget)
			}

			found = v.Handle()
		}
	}

	if !found.Valid() {
		return Session{}, opError("Server.FindSession", ErrNotFound)
	}

	return found, nil
}

// Client looks up an attached client terminal by its name (e.g. "/dev/pts/1"), verifies
// that it is currently connected, and returns a [Client] handle.
// Returns [ErrNotFound] if the client is not connected.
func (s *Server) Client(ctx context.Context, name ClientName) (Client, error) {
	if !name.Valid() {
		return Client{}, opError("Server.Client", invalid("client name"))
	}

	clients, err := s.ClientsWith(
		ctx,
		QueryOptions{Filter: Format(clientFilter(string(name)))},
	)
	if err != nil {
		return Client{}, opError("Server.Client", err)
	}

	for _, v := range clients {
		if v.Name == name {
			return v.Handle(), nil
		}
	}

	return Client{}, opError("Server.Client", ErrNotFound)
}

func (h handle) inspectWith(
	ctx context.Context,
	label string,
	opts QueryOptions,
) (rawRecord, error) {
	if err := h.check(); err != nil {
		return rawRecord{}, err
	}

	opCtx, op, err := h.server.begin(ctx)
	if err != nil {
		return rawRecord{}, err
	}
	defer op.close()

	return h.server.inspect(opCtx, label, op, h.kind, h.id, h.guard(), opts)
}

// Info queries the answering daemon for the current point-in-time metadata of this session.
// It validates daemon identity via guards to ensure the server has not restarted.
func (s Session) Info(ctx context.Context) (SessionInfo, error) {
	return s.InfoWith(ctx, QueryOptions{})
}

// InfoWith queries the answering daemon for the metadata of this session with custom query options.
func (s Session) InfoWith(ctx context.Context, opts QueryOptions) (SessionInfo, error) {
	rec, err := s.h.inspectWith(ctx, "Session.Info", opts)
	if err != nil {
		return SessionInfo{}, opError("Session.Info", err)
	}

	v, err := s.h.server.decodeSessionRecord(rec, s.h.expectedOrigin())
	if err != nil {
		return SessionInfo{}, afterError("Session.Info", err)
	}

	if v.ID != s.ID() {
		return SessionInfo{}, afterError("Session.Info", ErrProtocol)
	}

	return v, nil
}

// Info queries the answering daemon for the current point-in-time metadata of this window.
func (w Window) Info(ctx context.Context) (WindowInfo, error) {
	return w.InfoWith(ctx, QueryOptions{})
}

// InfoWith queries the answering daemon for the metadata of this window with custom query options.
func (w Window) InfoWith(ctx context.Context, opts QueryOptions) (WindowInfo, error) {
	rec, err := w.h.inspectWith(ctx, "Window.Info", opts)
	if err != nil {
		return WindowInfo{}, opError("Window.Info", err)
	}

	v, _, err := w.h.server.decodeWindowRecord(rec, w.h.expectedOrigin())
	if err != nil {
		return WindowInfo{}, afterError("Window.Info", err)
	}

	if v.ID != w.ID() {
		return WindowInfo{}, afterError("Window.Info", ErrProtocol)
	}

	return v, nil
}

// Info queries the answering daemon for the current point-in-time metadata of this pane.
func (p Pane) Info(ctx context.Context) (PaneInfo, error) {
	return p.InfoWith(ctx, QueryOptions{})
}

// InfoWith queries the answering daemon for the metadata of this pane with custom query options.
func (p Pane) InfoWith(ctx context.Context, opts QueryOptions) (PaneInfo, error) {
	rec, err := p.h.inspectWith(ctx, "Pane.Info", opts)
	if err != nil {
		return PaneInfo{}, opError("Pane.Info", err)
	}

	v, err := p.h.server.decodePaneRecord(rec, p.h.expectedOrigin())
	if err != nil {
		return PaneInfo{}, afterError("Pane.Info", err)
	}

	if v.ID != p.ID() {
		return PaneInfo{}, afterError("Pane.Info", ErrProtocol)
	}

	return v, nil
}

// Info queries the answering daemon for the current point-in-time metadata of this client.
func (c Client) Info(ctx context.Context) (ClientInfo, error) {
	return c.InfoWith(ctx, QueryOptions{})
}

// InfoWith queries the answering daemon for the metadata of this client with custom query options.
func (c Client) InfoWith(ctx context.Context, opts QueryOptions) (ClientInfo, error) {
	rec, err := c.h.inspectWith(ctx, "Client.Info", opts)
	if err != nil {
		return ClientInfo{}, opError("Client.Info", err)
	}

	v, err := c.h.server.decodeClientRecord(rec, c.h.expectedOrigin())
	if err != nil {
		return ClientInfo{}, afterError("Client.Info", err)
	}

	if v.Name != c.Name() {
		return ClientInfo{}, afterError("Client.Info", ErrProtocol)
	}

	return v, nil
}

// Info queries the answering daemon for the metadata of this specific window link slot.
// Asserts link guards to verify the window at this session index has not changed or been unlinked.
func (l WindowLink) Info(ctx context.Context) (WindowLinkInfo, error) {
	return l.InfoWith(ctx, QueryOptions{})
}

// InfoWith queries the answering daemon for the metadata of this window link slot with custom query options.
func (l WindowLink) InfoWith(ctx context.Context, opts QueryOptions) (WindowLinkInfo, error) {
	if err := l.check(); err != nil {
		return WindowLinkInfo{}, opError("WindowLink.Info", err)
	}

	opCtx, op, err := l.h.server.begin(ctx)
	if err != nil {
		return WindowLinkInfo{}, opError("WindowLink.Info", err)
	}
	defer op.close()

	rec, err := l.h.server.inspect(
		opCtx,
		"WindowLink.Info",
		op,
		ObjectKindWindow,
		l.target(),
		l.guard(),
		opts,
	)
	if err != nil {
		return WindowLinkInfo{}, opError("WindowLink.Info", err)
	}

	_, v, err := l.h.server.decodeWindowRecord(rec, &l.h.origin)
	if err != nil {
		return WindowLinkInfo{}, afterError("WindowLink.Info", err)
	}

	if v.SessionID != l.session || v.Index != l.index || v.WindowID != WindowID(l.h.id) {
		return WindowLinkInfo{}, afterError("WindowLink.Info", ErrLinkChanged)
	}

	return v, nil
}

// Window looks up and returns the parent [Window] handle containing this pane.
func (p Pane) Window(ctx context.Context) (Window, error) {
	v, err := p.Info(ctx)
	if err != nil {
		return Window{}, opError("Pane.Window", err)
	}

	return Window{h: v.h.withOrigin(string(v.WindowID), ObjectKindWindow)}, nil
}

// Windows returns all [WindowLink] handles linked into this session, ordered by slot index.
//
// Unlike [Server.Windows] which returns point-in-time snapshot metadata ([WindowInfo]),
// Session.Windows returns live operational [WindowLink] handles representing each slot.
// To retrieve point-in-time metadata snapshots for all windows and slots in this session,
// use [Session.WindowInfos].
func (s Session) Windows(ctx context.Context) ([]WindowLink, error) {
	if err := s.h.check(); err != nil {
		return nil, opError("Session.Windows", err)
	}

	opCtx, op, err := s.h.server.begin(ctx)
	if err != nil {
		return nil, opError("Session.Windows", err)
	}
	defer op.close()

	_, links, err := s.h.server.windows(opCtx, "Session.Windows", op, s.h.origin, s.h.id)
	if err != nil {
		return nil, opError("Session.Windows", err)
	}

	out := make([]WindowLink, 0, len(links))
	for _, l := range links {
		out = append(out, l.Handle())
	}

	return out, nil
}

// WindowInfos queries all window metadata and link slots for this session in a single round-trip.
func (s Session) WindowInfos(ctx context.Context) ([]WindowInfo, []WindowLinkInfo, error) {
	if err := s.h.check(); err != nil {
		return nil, nil, opError("Session.WindowInfos", err)
	}

	opCtx, op, err := s.h.server.begin(ctx)
	if err != nil {
		return nil, nil, opError("Session.WindowInfos", err)
	}
	defer op.close()

	windows, links, err := s.h.server.windows(opCtx, "Session.WindowInfos", op, s.h.origin, s.h.id)
	if err != nil {
		return nil, nil, opError("Session.WindowInfos", err)
	}

	return windows, links, nil
}

// Links queries all session slots across the entire daemon where this window is currently linked.
// Returns [ErrNotFound] if the window has been closed or unlinked from all sessions.
func (w Window) Links(ctx context.Context) ([]WindowLink, error) {
	if err := w.h.check(); err != nil {
		return nil, opError("Window.Links", err)
	}

	opCtx, op, err := w.h.server.begin(ctx)
	if err != nil {
		return nil, opError("Window.Links", err)
	}
	defer op.close()

	_, links, err := w.h.server.windowsWith(
		opCtx,
		"Window.Links",
		op,
		w.h.origin,
		QueryOptions{Filter: Format(eqFormat("window_id", w.h.id))},
		"",
	)
	if err != nil {
		return nil, opError("Window.Links", err)
	}

	out := []WindowLink{}

	for _, l := range links {
		if l.WindowID == w.ID() {
			out = append(out, l.Handle())
		}
	}

	if len(out) == 0 {
		return nil, opError("Window.Links", ErrNotFound)
	}

	return out, nil
}

// Panes queries all panes currently belonging to this window, sorted by numeric pane ID.
func (w Window) Panes(ctx context.Context) ([]PaneInfo, error) {
	return w.PanesWith(ctx, QueryOptions{})
}

// PanesWith filters panes in this window and fetches additional fields.
func (w Window) PanesWith(ctx context.Context, opts QueryOptions) ([]PaneInfo, error) {
	if err := w.h.check(); err != nil {
		return nil, opError("Window.Panes", err)
	}

	opCtx, op, err := w.h.server.begin(ctx)
	if err != nil {
		return nil, opError("Window.Panes", err)
	}

	defer op.close()

	p, err := w.h.server.panes(opCtx, "Window.Panes", op, w.h.origin, opts, w.h.id)
	if err != nil {
		return nil, opError("Window.Panes", err)
	}

	return p, nil
}

// ActivePane returns a handle to the currently focused pane inside this window.
// Returns [ErrNotFound] if the window contains no active pane.
func (w Window) ActivePane(ctx context.Context) (Pane, error) {
	panes, err := w.PanesWith(ctx, QueryOptions{Filter: Format("#{pane_active}")})
	if err != nil {
		return Pane{}, opError("Window.ActivePane", err)
	}

	for _, p := range panes {
		if p.Active {
			return p.Handle(), nil
		}
	}

	return Pane{h: zeroHandle}, opError("Window.ActivePane", ErrNotFound)
}

// Format evaluates an explicit tmux format expression in the target pane's context
// and returns the expanded output bytes without trimming.
func (p Pane) Format(ctx context.Context, expr Format) ([]byte, error) {
	return p.h.format(ctx, "Pane.Format", expr)
}

// FormatMulti evaluates multiple explicit tmux format expressions in the target pane's context
// and returns the expanded output bytes in input order without trimming.
func (p Pane) FormatMulti(ctx context.Context, exprs ...Format) ([][]byte, error) {
	return p.h.formatMulti(ctx, "Pane.FormatMulti", exprs)
}

// Format evaluates an expression in this session's context.
func (s Session) Format(ctx context.Context, expr Format) ([]byte, error) {
	return s.h.format(ctx, "Session.Format", expr)
}

// FormatMulti evaluates multiple expressions in this session's context.
func (s Session) FormatMulti(ctx context.Context, exprs ...Format) ([][]byte, error) {
	return s.h.formatMulti(ctx, "Session.FormatMulti", exprs)
}

// Format evaluates an expression in this window's context.
func (w Window) Format(ctx context.Context, expr Format) ([]byte, error) {
	return w.h.format(ctx, "Window.Format", expr)
}

// FormatMulti evaluates multiple expressions in this window's context.
func (w Window) FormatMulti(ctx context.Context, exprs ...Format) ([][]byte, error) {
	return w.h.formatMulti(ctx, "Window.FormatMulti", exprs)
}

// Format evaluates an expression in this client's context.
func (c Client) Format(ctx context.Context, expr Format) ([]byte, error) {
	return c.h.format(ctx, "Client.Format", expr)
}

// FormatMulti evaluates multiple expressions in this client's context.
func (c Client) FormatMulti(ctx context.Context, exprs ...Format) ([][]byte, error) {
	return c.h.formatMulti(ctx, "Client.FormatMulti", exprs)
}

func (h handle) format(ctx context.Context, label string, expr Format) ([]byte, error) {
	results, err := h.formatMulti(ctx, label, []Format{expr})
	if err != nil {
		return nil, err
	}

	return results[0], nil
}

// formatPlan expands format in this object's own context. display-message -c would expand
// session fields from the default target rather than the client's session, so clients use list-clients.
func (h handle) formatPlan(format string) plan {
	if h.kind == ObjectKindClient {
		return recordsPlan(command("list-clients", "-f", clientFilter(h.id), "-F", format))
	}

	return recordsPlan(command("display-message", "-p", "-t", h.id, format))
}

func rawFormats(exprs []Format) ([]string, error) {
	raw := make([]string, len(exprs))
	for i, expr := range exprs {
		if !wire.ValidString(string(expr)) {
			return nil, invalid("format")
		}

		raw[i] = string(expr)
	}

	return raw, nil
}

func (h handle) formatMulti(ctx context.Context, label string, exprs []Format) ([][]byte, error) {
	if len(exprs) == 0 {
		return [][]byte{}, nil
	}

	if err := h.check(); err != nil {
		return nil, opError(label, err)
	}

	rawExprs, err := rawFormats(exprs)
	if err != nil {
		return nil, opError(label, err)
	}

	opCtx, op, err := h.server.begin(ctx)
	if err != nil {
		return nil, opError(label, err)
	}
	defer op.close()

	r, err := h.server.execute(
		opCtx,
		op,
		h.formatPlan(wire.ExpressionsFormat(rawExprs)),
		h.guard(),
		nil,
	)
	if err != nil {
		return nil, opError(label, err)
	}

	records, err := wire.ParseRecords(r.Stdout, len(exprs))
	if err == nil && h.kind == ObjectKindClient && len(records) == 0 {
		return nil, opError(label, ErrNotFound)
	}

	if err != nil || len(records) != 1 {
		return nil, afterError(label, errors.Join(err, wire.ErrRecord))
	}

	out := make([][]byte, len(records[0]))
	for i, s := range records[0] {
		out[i] = []byte(s)
	}

	return out, nil
}
