package tmux

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

// readBoundary separates request outputs; every request selects at least one field, so a zero-field record cannot be
// a row.
const (
	readBoundary            = "TGO1:0:"
	readSectionMarkerPrefix = "TGO-SEC-1:"
)

type (
	// OptionReadRequest requests one scalar option (native or @user) in a [Server.Read] call.
	// Set Scope to [ScopeServer], [ScopeGlobalSession], or [ScopeGlobalWindow] without a handle,
	// or supply Session, Window, or Pane for a handle-scoped option.
	//
	//exhaustruct:optional
	OptionReadRequest struct {
		Scope   Scope
		Session Session
		Window  Window
		Pane    Pane
		Name    string
	}

	// OptionListRequest requests all options in one scope in a [Server.Read] call.
	// Set Scope to [ScopeServer], [ScopeGlobalSession], or [ScopeGlobalWindow] without a handle,
	// or supply Session, Window, or Pane for a handle-scoped option list.
	//
	//exhaustruct:optional
	OptionListRequest struct {
		Scope   Scope
		Session Session
		Window  Window
		Pane    Pane
		Options ListOptionOptions
	}

	// EnvironmentReadRequest requests all environment entries in a server or session scope
	// in a [Server.Read] call. When Session is valid, that session's environment is queried;
	// otherwise the global server environment is queried.
	//
	//exhaustruct:optional
	EnvironmentReadRequest struct {
		Scope   Scope
		Session Session
		Options ListEnvironmentOptions
	}

	// ReadRequest selects the server-wide lists, projected record queries, options, and
	// environments returned by [Server.Read]. Each present list entry is queried with its own
	// [QueryOptions]; absent entries are not queried.
	//
	// Requests containing only Sessions, Windows, Panes, Clients, Buffers, and Records are
	// record-framed and work on both subprocess and control transports. Requests that include
	// options or environments require subprocess transport.
	//
	//exhaustruct:optional
	ReadRequest struct {
		Sessions             Value[QueryOptions]
		Windows              Value[QueryOptions]
		Panes                Value[QueryOptions]
		Clients              Value[QueryOptions]
		Buffers              bool
		Records              []RecordQuery
		ServerUserOptions    []string
		GlobalSessionOptions []string
		Options              []OptionReadRequest
		OptionLists          []OptionListRequest
		Environments         []EnvironmentReadRequest
	}

	// ReadResult holds the lists, projected records, options, and environments returned by
	// [Server.Read], all answered by the daemon in Server.
	ReadResult struct {
		Server               ServerInfo
		Sessions             []SessionInfo
		Windows              []WindowInfo
		Links                []WindowLinkInfo
		Panes                []PaneInfo
		Clients              []ClientInfo
		Buffers              []BufferInfo
		Records              []RecordSet
		ServerUserOptions    map[string]Value[string]
		GlobalSessionOptions map[string]Value[string]
		Options              []OptionValue[string]
		OptionLists          [][]OptionEntry
		Environments         [][]EnvironmentEntry
	}
)

type readRequest struct {
	kind   ObjectKind
	fields []string
	node   wireNode
	//exhaustruct:optional
	omitsIdentity bool
	//exhaustruct:optional
	isBuffers bool
	//exhaustruct:optional
	recordIdx int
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
	req.recordIdx = -1

	return req, err
}

func bufferListRequest() readRequest {
	fields := []string{"buffer_name", "buffer_size", "buffer_created"}

	return readRequest{
		kind:          "buffer",
		fields:        fields,
		node:          leaf(command("list-buffers", "-F", wire.RecordFormat(fields))),
		omitsIdentity: true,
		isBuffers:     true,
		recordIdx:     -1,
	}
}

func recordQueryRequest(query RecordQuery) (readRequest, error) {
	fields, err := queryFields(nil, query.Fields)
	if err != nil {
		return readRequest{}, err
	}

	if len(fields) == 0 || len(fields) > wire.MaxRecordFields {
		return readRequest{}, invalid("field count")
	}

	req, err := listFields(query.Kind, fields, query.Filter, "")
	req.recordIdx = -1

	return req, err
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

	return readRequest{
		kind:      kind,
		fields:    fields,
		node:      leaf(command(name, args...)),
		recordIdx: -1,
	}, nil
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

	return readRequest{kind: kind, fields: fields, node: leaf(c), recordIdx: -1}, nil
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
) (ServerInfo, [][]rawRecord, error) {
	info, rows, _, err := s.readRecordsWithSections(
		ctx,
		label,
		op,
		requests,
		nil,
		readBoundary,
		nil,
	)

	return info, rows, err
}

func (s *Server) readRecordsWithSections(
	ctx context.Context,
	label string,
	op *operation,
	requests []readRequest,
	rawSections []rawSection,
	rawBoundary string,
	g *guard,
) (ServerInfo, [][]rawRecord, [][]byte, error) {
	probed := s.conn == nil && s.lifetime == nil
	p := buildReadPlanSections(probed, requests, rawSections, rawBoundary)

	r, err := s.execute(ctx, op, p, g, nil)
	if err != nil {
		if probed && !bytes.HasPrefix(r.Stdout, []byte(wire.RecordPrefix)) {
			return ServerInfo{}, nil, nil, &discoveryError{Err: err}
		}

		return ServerInfo{}, nil, nil, err
	}

	info, rows, chunks, err := s.decodeReadWithSections(
		r.Stdout,
		probed,
		requests,
		len(rawSections),
		rawBoundary,
	)
	if err == nil {
		return info, rows, chunks, nil
	}

	if !errors.Is(err, wire.ErrRecord) {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	time.Sleep(retryBackoff)

	retried, retryErr := s.execute(ctx, op, p, g, nil)
	if retryErr != nil {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	retriedInfo, retriedRows, retriedChunks, decodeErr := s.decodeReadWithSections(
		retried.Stdout,
		probed,
		requests,
		len(rawSections),
		rawBoundary,
	)
	if decodeErr != nil {
		return ServerInfo{}, nil, nil, readError(label, err)
	}

	return retriedInfo, retriedRows, retriedChunks, nil
}

func buildReadPlanSections(
	probed bool,
	requests []readRequest,
	rawSections []rawSection,
	rawBoundary string,
) plan {
	total := len(requests) + len(rawSections)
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

	for i, raw := range rawSections {
		switch {
		case i == 0 && len(requests) > 0:
			nodes = append(nodes, leaf(command("display-message", "-p", readBoundary)))
		case i > 0:
			nodes = append(nodes, leaf(command("display-message", "-p", rawBoundary)))
		}

		nodes = append(nodes, raw.node)
	}

	mode := replyRecords
	if len(rawSections) > 0 {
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
) (ServerInfo, [][]rawRecord, error) {
	info, rows, _, err := s.decodeReadWithSections(data, probed, requests, 0, readBoundary)

	return info, rows, err
}

func (s *Server) decodeReadWithSections(
	data []byte,
	probed bool,
	requests []readRequest,
	rawCount int,
	rawBoundary string,
) (ServerInfo, [][]rawRecord, [][]byte, error) {
	info, rest, err := s.decodeReadIdentity(data, probed)
	if err != nil {
		return ServerInfo{}, nil, nil, err
	}

	out, rest, err := decodeReadListSections(rest, &info, requests, rawCount > 0)
	if err != nil {
		return ServerInfo{}, nil, nil, err
	}

	if rawCount == 0 {
		return info, out, nil, nil
	}

	chunks, ok := splitLineBoundary(rest, rawBoundary, rawCount)
	if !ok {
		return ServerInfo{}, nil, nil, decodeError("read", "boundary", wire.ErrRecord)
	}

	return info, out, chunks, nil
}

func (s *Server) decodeReadIdentity(data []byte, probed bool) (ServerInfo, []byte, error) {
	if !probed {
		if s.lifetime != nil {
			return s.lifetime.verified(), data, nil
		}

		return s.conn.verified(), data, nil
	}

	values, rest, err := wire.ParseRecordSlice(data)
	if err != nil || len(values) != len(schema.Identity) {
		return ServerInfo{}, nil, &discoveryError{
			Err: decodeError("server", "record", wire.ErrRecord),
		}
	}

	info, err := s.serverInfoRecord(rawRecord{fields: schema.Identity, values: values})
	if err != nil {
		return ServerInfo{}, nil, &discoveryError{Err: err}
	}

	return info, rest, nil
}

func decodeReadListSections(
	data []byte,
	info *ServerInfo,
	requests []readRequest,
	hasRaw bool,
) ([][]rawRecord, []byte, error) {
	if len(requests) == 0 {
		return nil, data, nil
	}

	out := make([][]rawRecord, len(requests))
	current := 0
	rest := data

	for len(rest) > 0 {
		values, tail, err := wire.ParseRecordSlice(rest)
		if err != nil {
			return nil, nil, decodeError(string(requests[current].kind), "record", err)
		}

		rest = tail

		if len(values) == 0 {
			current++
			if current == len(requests) {
				if hasRaw {
					return out, rest, nil
				}

				return nil, nil, decodeError("read", "boundary", wire.ErrRecord)
			}

			continue
		}

		req := requests[current]
		if len(values) != len(req.fields) {
			return nil, nil, decodeError(string(req.kind), "record", wire.ErrRecord)
		}

		rec := rawRecord{fields: req.fields, values: values}
		if req.omitsIdentity {
			rec.identity = info
		}

		out[current] = append(out[current], rec)
	}

	if hasRaw || current != len(requests)-1 {
		return nil, nil, decodeError("read", "boundary", wire.ErrRecord)
	}

	return out, rest, nil
}

func splitBoundarySections(data []byte, count int) ([][]byte, bool) {
	return splitLineBoundary(data, readBoundary, count)
}

func splitLineBoundary(data []byte, boundary string, count int) ([][]byte, bool) {
	sections := make([][]byte, 0, count)
	boundaryLine := []byte(boundary)
	start := 0
	pos := 0

	for pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			break
		}

		lineEnd := pos + nl
		if bytes.Equal(data[pos:lineEnd], boundaryLine) {
			sections = append(sections, data[start:pos])
			pos = lineEnd + 1
			start = pos

			continue
		}

		pos = lineEnd + 1
	}

	sections = append(sections, data[start:])
	if len(sections) != count {
		return nil, false
	}

	return sections, true
}

func recordMap(fields []string, values []string) map[string]string {
	m := make(map[string]string, len(fields))
	for i, f := range fields {
		m[f] = values[i]
	}

	return m
}

func (s *Server) serverInfoRecord(rec rawRecord) (ServerInfo, error) {
	d := &recordDecoder{kind: "server", record: rec, offset: 0}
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

	return ServerInfo{rawRecord: rec, Identity: id, Version: v}, nil
}

// verifiedInfo returns the daemon identity a control connection established at attach,
// or probes the daemon over a fresh subprocess.
func (s *Server) verifiedInfo(ctx context.Context, op *operation) (ServerInfo, error) {
	if s.lifetime != nil {
		return s.lifetime.verified(), nil
	}

	if s.conn != nil {
		return s.conn.verified(), nil
	}

	return s.probe(ctx, op)
}

// Read queries the requested lists, projected records, options, and environments in as few
// tmux command lists as the command size limit allows (typically one subprocess or one
// control-mode request). All sections observe the same verified daemon. If any section fails,
// Read returns the error without partial results.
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
	requests, rawSections, g, err := s.buildReadParts(request)
	if err != nil {
		return ReadResult{}, err
	}

	rawBoundary := readBoundary
	if len(request.Environments) > 0 {
		rawBoundary = readSectionMarkerPrefix + rand.Text()
	}

	planChunks, err := s.splitReadChunks(requests, rawSections, rawBoundary, g)
	if err != nil {
		return ReadResult{}, err
	}

	info, rows, chunks, err := s.readRecordsWithSections(
		ctx,
		label,
		op,
		planChunks.firstRequests,
		planChunks.firstRaw,
		rawBoundary,
		g,
	)
	if err != nil {
		return ReadResult{}, err
	}

	for _, extraReqChunk := range planChunks.extraRequests {
		extraRows, chunkErr := s.runRecordReadChunk(ctx, label, op, extraReqChunk, info)
		if chunkErr != nil {
			return ReadResult{}, chunkErr
		}

		rows = append(rows, extraRows...)
	}

	for _, extraChunk := range planChunks.extraRaw {
		extraChunks, chunkErr := s.runRawReadChunk(ctx, op, extraChunk, rawBoundary, info.Identity)
		if chunkErr != nil {
			return ReadResult{}, chunkErr
		}

		chunks = append(chunks, extraChunks...)
	}

	return s.decodeReadResult(label, info, request, requests, rows, rawSections, chunks)
}

func (r ReadRequest) requiresSubprocess() bool {
	return len(r.ServerUserOptions) > 0 ||
		len(r.GlobalSessionOptions) > 0 ||
		len(r.Options) > 0 ||
		len(r.OptionLists) > 0 ||
		len(r.Environments) > 0
}
