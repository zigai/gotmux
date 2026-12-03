package tmux

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

// readBoundary separates request outputs; every request selects at least one field, so a zero-field record cannot be
// a row.
const readBoundary = "TGO1:0:"

// ReadRequest selects the server-wide lists and scalar user options returned by [Server.Read].
// Each present list entry is queried with its own [QueryOptions]; absent entries are not queried.
// Requests that include user options require subprocess transport because show-options output is
// raw text rather than record-framed.
//
//exhaustruct:optional
type ReadRequest struct {
	Sessions             Value[QueryOptions]
	Windows              Value[QueryOptions]
	Panes                Value[QueryOptions]
	Clients              Value[QueryOptions]
	ServerUserOptions    []string
	GlobalSessionOptions []string
}

// ReadResult holds the lists and user options returned by [Server.Read], all answered by the daemon
// in Server.
type ReadResult struct {
	Server               ServerInfo
	Sessions             []SessionInfo
	Windows              []WindowInfo
	Links                []WindowLinkInfo
	Panes                []PaneInfo
	Clients              []ClientInfo
	ServerUserOptions    map[string]Value[string]
	GlobalSessionOptions map[string]Value[string]
}

type optionReadRequest struct {
	scope Scope
	name  string
	node  wireNode
}

type readRequest struct {
	kind   ObjectKind
	fields []string
	node   wireNode
	//exhaustruct:optional
	omitsIdentity bool
}

func listRequest(
	kind ObjectKind,
	opts QueryOptions,
	target string,
	scope ...string,
) (readRequest, error) {
	fields, err := queryFields(fieldsFor(kind), opts.ExtraFields)
	if err != nil {
		return readRequest{}, err
	}

	return listFields(kind, fields, opts.Filter, target, scope...)
}

func serverListRequest(kind ObjectKind, opts QueryOptions) (readRequest, error) {
	fields, err := queryFields(fieldsFor(kind), opts.ExtraFields)
	if err != nil {
		return readRequest{}, err
	}

	req, err := listFields(kind, fields[len(schema.Identity):], opts.Filter, "")
	req.omitsIdentity = true

	return req, err
}

func recordQueryRequest(query RecordQuery) (readRequest, error) {
	fields, err := queryFields(nil, query.Fields)
	if err != nil {
		return readRequest{}, err
	}

	if len(fields) == 0 || len(fields) > wire.MaxRecordFields {
		return readRequest{}, invalid("field count")
	}

	return listFields(query.Kind, fields, query.Filter, "")
}

func listFields(
	kind ObjectKind,
	fields []string,
	filter Format,
	target string,
	scope ...string,
) (readRequest, error) {
	name, args, err := listCommandAndArgs(kind, target)
	if err != nil {
		return readRequest{}, err
	}

	args = append(args, scope...)

	if target != "" {
		args = append(args, "-t", target)
	}

	if filter != "" {
		if !wire.ValidString(string(filter)) {
			return readRequest{}, invalid("filter")
		}

		args = append(args, "-f", string(filter))
	}

	args = append(args, "-F", wire.RecordFormat(fields))

	return readRequest{kind: kind, fields: fields, node: leaf(command(name, args...))}, nil
}

func inspectRequest(kind ObjectKind, target string, opts QueryOptions) (readRequest, error) {
	fields, err := queryFields(fieldsFor(kind), opts.ExtraFields)
	if err != nil {
		return readRequest{}, err
	}

	c := command("display-message", "-p", "-t", target, wire.RecordFormat(fields))
	if kind == ObjectKindClient {
		// display-message -c expands session fields from the default target, not the client's session.
		c = command("list-clients", "-f", clientFilter(target), "-F", wire.RecordFormat(fields))
	}

	return readRequest{kind: kind, fields: fields, node: leaf(c)}, nil
}

func identityNode() wireNode {
	return leaf(command("display-message", "-p", wire.RecordFormat(schema.Identity)))
}

// readRecords runs requests as one tmux command list. A control connection verified its daemon
// when it attached; otherwise the list starts with an identity probe answered by the
// same daemon in the same round trip.
func (s *Server) readRecords(
	ctx context.Context,
	label string,
	op *operation,
	requests []readRequest,
) (ServerInfo, [][]map[string]string, error) {
	info, rows, _, err := s.readRecordsWithOptions(ctx, label, op, requests, nil)

	return info, rows, err
}

func (s *Server) readRecordsWithOptions(
	ctx context.Context,
	label string,
	op *operation,
	requests []readRequest,
	options []optionReadRequest,
) (ServerInfo, [][]map[string]string, []Value[string], error) {
	probed := s.conn == nil
	p := buildReadPlan(probed, requests, options)

	r, err := s.execute(ctx, op, p, nil, nil)
	if err != nil {
		if probed && !bytes.HasPrefix(r.Stdout, []byte(wire.RecordPrefix)) {
			return ServerInfo{}, nil, nil, &discoveryError{Err: err}
		}

		return ServerInfo{}, nil, nil, err
	}

	info, rows, optVals, err := s.decodeReadWithOptions(label, r.Stdout, probed, requests, options)
	if err == nil {
		return info, rows, optVals, nil
	}

	if !errors.Is(err, wire.ErrRecord) {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	time.Sleep(retryBackoff)

	retried, retryErr := s.execute(ctx, op, p, nil, nil)
	if retryErr != nil {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	retriedInfo, retriedRows, retriedOpts, decodeErr := s.decodeReadWithOptions(
		label,
		retried.Stdout,
		probed,
		requests,
		options,
	)
	if decodeErr != nil {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	return retriedInfo, retriedRows, retriedOpts, nil
}

func buildReadPlan(probed bool, requests []readRequest, options []optionReadRequest) plan {
	total := len(requests) + len(options)

	nodes := make([]wireNode, 0, 2*total+1)
	if probed {
		nodes = append(nodes, identityNode())
	}

	section := 0
	for _, r := range requests {
		if section > 0 {
			nodes = append(nodes, leaf(command("display-message", "-p", readBoundary)))
		}

		nodes = append(nodes, r.node)
		section++
	}

	for _, opt := range options {
		if section > 0 {
			nodes = append(nodes, leaf(command("display-message", "-p", readBoundary)))
		}

		nodes = append(nodes, opt.node)
		section++
	}

	mode := replyRecords
	if len(options) > 0 {
		mode = replyRaw
	}

	return plan{nodes: nodes, mode: mode, allowStart: false}
}

func readError(label string, err error) error {
	if _, ok := errors.AsType[*discoveryError](err); ok {
		return err
	}

	return afterError(label, err)
}

func (s *Server) decodeRead(
	data []byte,
	probed bool,
	requests []readRequest,
) (ServerInfo, [][]map[string]string, error) {
	info, rows, _, err := s.decodeReadWithOptions("Server.Read", data, probed, requests, nil)

	return info, rows, err
}

func (s *Server) decodeReadWithOptions(
	label string,
	data []byte,
	probed bool,
	requests []readRequest,
	options []optionReadRequest,
) (ServerInfo, [][]map[string]string, []Value[string], error) {
	reader := bytes.NewReader(data)

	info, err := s.decodeReadIdentity(reader, probed)
	if err != nil {
		return ServerInfo{}, nil, nil, err
	}

	out, err := decodeReadListSections(reader, info, requests, len(options) > 0)
	if err != nil {
		return ServerInfo{}, nil, nil, err
	}

	if len(options) == 0 {
		return info, out, nil, nil
	}

	remaining := data[len(data)-reader.Len():]

	values, err := decodeReadOptionSections(label, remaining, options)
	if err != nil {
		return ServerInfo{}, nil, nil, err
	}

	return info, out, values, nil
}

func (s *Server) decodeReadIdentity(reader *bytes.Reader, probed bool) (ServerInfo, error) {
	if !probed {
		return s.conn.verified(), nil
	}

	values, err := wire.ReadRecordFields(reader, int64(reader.Len()))
	if err != nil || len(values) != len(schema.Identity) {
		return ServerInfo{}, &discoveryError{
			Err: decodeError("server", "record", wire.ErrRecord),
		}
	}

	info, err := s.serverInfo(recordMap(schema.Identity, values))
	if err != nil {
		return ServerInfo{}, &discoveryError{Err: err}
	}

	return info, nil
}

func decodeReadListSections(
	reader *bytes.Reader,
	info ServerInfo,
	requests []readRequest,
	hasOptions bool,
) ([][]map[string]string, error) {
	if len(requests) == 0 {
		return nil, nil
	}

	out := make([][]map[string]string, len(requests))
	current := 0

	for reader.Len() > 0 {
		values, err := wire.ReadRecordFields(reader, int64(reader.Len()))
		if err != nil {
			return nil, decodeError(string(requests[current].kind), "record", err)
		}

		if len(values) == 0 {
			current++
			if current == len(requests) {
				if hasOptions {
					return out, nil
				}

				return nil, decodeError("read", "boundary", wire.ErrRecord)
			}

			continue
		}

		if len(values) != len(requests[current].fields) {
			return nil, decodeError(
				string(requests[current].kind),
				"record",
				wire.ErrRecord,
			)
		}

		out[current] = append(out[current], requests[current].row(values, info))
	}

	if hasOptions || current != len(requests)-1 {
		return nil, decodeError("read", "boundary", wire.ErrRecord)
	}

	return out, nil
}

func decodeReadOptionSections(
	label string,
	data []byte,
	options []optionReadRequest,
) ([]Value[string], error) {
	chunks := bytes.Split(data, []byte(readBoundary+"\n"))
	if len(chunks) != len(options) {
		return nil, decodeError("read", "boundary", wire.ErrRecord)
	}

	values := make([]Value[string], len(options))
	for i, opt := range options {
		val, err := decodeScalarOption(label, opt.name, chunks[i])
		if err != nil {
			return nil, err
		}

		values[i] = val
	}

	return values, nil
}

func (r readRequest) row(values []string, info ServerInfo) map[string]string {
	row := recordMap(r.fields, values)
	if r.omitsIdentity {
		for _, f := range schema.Identity {
			row[f] = info.raw[f]
		}
	}

	return row
}

func recordMap(fields []string, values []string) map[string]string {
	m := make(map[string]string, len(fields))
	for i, f := range fields {
		m[f] = values[i]
	}

	return m
}

func (s *Server) serverInfo(raw map[string]string) (ServerInfo, error) {
	d := &recordDecoder{kind: "server", raw: raw}
	id := s.decodeIdentity(d)

	if s.bound != nil && s.bound.valid() && d.err == nil && !id.sameDaemon(*s.bound) {
		d.fail("identity", ErrServerChanged)
	}

	v, err := daemonVersion(d)
	if d.err != nil {
		return ServerInfo{}, afterError("Server.Probe", d.err)
	}

	if err != nil {
		return ServerInfo{}, err
	}

	return ServerInfo{rawRecord: rawRecord{raw: raw}, Identity: id, Version: v}, nil
}

// verifiedInfo returns the daemon identity a control connection established at attach,
// or probes the daemon over a fresh subprocess.
func (s *Server) verifiedInfo(ctx context.Context, op *operation) (ServerInfo, error) {
	if s.conn != nil {
		return s.conn.verified(), nil
	}

	return s.probe(ctx, op)
}

// Read queries the requested lists in one tmux command list: one subprocess, or one
// request on a control connection. tmux runs the list without interleaving other
// clients' commands, so all lists observe the same daemon state. If any list fails,
// tmux skips the rest and Read returns the error without partial results.
func (s *Server) Read(ctx context.Context, request ReadRequest) (ReadResult, error) {
	const label = "Server.Read"

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return ReadResult{}, opError(label, err)
	}
	defer op.close()

	out, err := s.readLists(opCtx, label, op, request)

	return out, opError(label, err)
}

func (s *Server) readLists(
	ctx context.Context,
	label string,
	op *operation,
	request ReadRequest,
) (ReadResult, error) {
	requests, options, err := request.parts()
	if err != nil {
		return ReadResult{}, err
	}

	info, rows, optVals, err := s.readRecordsWithOptions(ctx, label, op, requests, options)
	if err != nil {
		return ReadResult{}, err
	}

	return s.decodeReadResult(label, info, requests, rows, options, optVals)
}

func (r ReadRequest) parts() ([]readRequest, []optionReadRequest, error) {
	selected := []struct {
		kind ObjectKind
		opts Value[QueryOptions]
	}{
		{ObjectKindSession, r.Sessions},
		{ObjectKindWindow, r.Windows},
		{ObjectKindPane, r.Panes},
		{ObjectKindClient, r.Clients},
	}

	var requests []readRequest

	for _, entry := range selected {
		opts, ok := entry.opts.Get()
		if !ok {
			continue
		}

		req, err := serverListRequest(entry.kind, opts)
		if err != nil {
			return nil, nil, err
		}

		requests = append(requests, req)
	}

	options, err := appendOptionReadRequests(nil, ScopeServer, "-s", r.ServerUserOptions)
	if err != nil {
		return nil, nil, err
	}

	options, err = appendOptionReadRequests(
		options,
		ScopeGlobalSession,
		"-g",
		r.GlobalSessionOptions,
	)
	if err != nil {
		return nil, nil, err
	}

	if len(requests) == 0 && len(options) == 0 {
		return nil, nil, invalid("read request")
	}

	return requests, options, nil
}

func appendOptionReadRequests(
	dst []optionReadRequest,
	scope Scope,
	scopeFlag string,
	names []string,
) ([]optionReadRequest, error) {
	seen := make(map[string]bool, len(names))

	for _, name := range names {
		if !scalarUserOptionName(name) {
			return nil, invalid("user option name")
		}

		if seen[name] {
			continue
		}

		seen[name] = true
		dst = append(dst, optionReadRequest{
			scope: scope,
			name:  name,
			node:  leaf(command("show-options", scopeFlag, "-q", "--", name)),
		})
	}

	return dst, nil
}

func (s *Server) decodeReadResult(
	label string,
	info ServerInfo,
	requests []readRequest,
	rows [][]map[string]string,
	options []optionReadRequest,
	optVals []Value[string],
) (ReadResult, error) {
	out := ReadResult{
		Server:               info,
		Sessions:             nil,
		Windows:              nil,
		Links:                nil,
		Panes:                nil,
		Clients:              nil,
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	}

	var err error

	for i, req := range requests {
		switch req.kind {
		case ObjectKindSession:
			out.Sessions, err = s.decodeSessions(label, rows[i], info.Identity)
		case ObjectKindWindow:
			out.Windows, out.Links, err = s.decodeWindows(label, rows[i], info.Identity)
		case ObjectKindPane:
			out.Panes, err = s.decodePanes(label, rows[i], info.Identity)
		case ObjectKindClient:
			out.Clients, err = s.decodeClients(label, rows[i], info.Identity)
		case ObjectKindWindowLink:
			err = invalid("object kind")
		}

		if err != nil {
			return ReadResult{}, err
		}
	}

	assignReadOptions(&out, options, optVals)

	return out, nil
}

func assignReadOptions(
	out *ReadResult,
	options []optionReadRequest,
	optVals []Value[string],
) {
	for i, opt := range options {
		switch opt.scope {
		case ScopeServer:
			if out.ServerUserOptions == nil {
				out.ServerUserOptions = make(map[string]Value[string])
			}

			out.ServerUserOptions[opt.name] = optVals[i]
		case ScopeGlobalSession:
			if out.GlobalSessionOptions == nil {
				out.GlobalSessionOptions = make(map[string]Value[string])
			}

			out.GlobalSessionOptions[opt.name] = optVals[i]
		case ScopeSession, ScopeGlobalWindow, ScopeWindow, ScopePane:
		}
	}
}
