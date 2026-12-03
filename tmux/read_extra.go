package tmux

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/zigai/gotmux/internal/wire"
)

const (
	rawSectionUserOption rawSectionKind = iota
	rawSectionOptionLocal
	rawSectionOptionEffective
	rawSectionOptionList
	rawSectionEnvironment
)

const readFollowUpReserve = 512

type (
	rawSectionKind uint8

	rawSection struct {
		kind   rawSectionKind
		index  int
		scope  Scope
		name   string
		hidden bool
		target optionTarget
		node   wireNode
	}

	readPlanChunks struct {
		firstRequests []readRequest
		extraRequests [][]readRequest
		firstRaw      []rawSection
		extraRaw      [][]rawSection
	}
)

func (s *Server) buildReadParts(
	request ReadRequest,
) ([]readRequest, []rawSection, *guard, error) {
	requests, err := buildRecordRequests(request)
	if err != nil {
		return nil, nil, nil, err
	}

	var (
		sections []rawSection
		g        *guard
	)

	sections, err = appendUserOptionSections(sections, ScopeServer, "-s", request.ServerUserOptions)
	if err != nil {
		return nil, nil, nil, err
	}

	sections, err = appendUserOptionSections(
		sections,
		ScopeGlobalSession,
		"-g",
		request.GlobalSessionOptions,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	sections, g, err = s.appendOptionReadSections(sections, g, request.Options)
	if err != nil {
		return nil, nil, nil, err
	}

	sections, g, err = s.appendOptionListSections(sections, g, request.OptionLists)
	if err != nil {
		return nil, nil, nil, err
	}

	sections, g, err = s.appendEnvironmentSections(sections, g, request.Environments)
	if err != nil {
		return nil, nil, nil, err
	}

	if len(requests) == 0 && len(sections) == 0 {
		return nil, nil, nil, invalid("read request")
	}

	return requests, sections, g, nil
}

func buildRecordRequests(r ReadRequest) ([]readRequest, error) {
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
			return nil, err
		}

		requests = append(requests, req)
	}

	if r.Buffers {
		requests = append(requests, bufferListRequest())
	}

	for i, q := range r.Records {
		req, err := recordQueryRequest(q)
		if err != nil {
			return nil, err
		}

		req.recordIdx = i
		requests = append(requests, req)
	}

	return requests, nil
}

func appendUserOptionSections(
	dst []rawSection,
	scope Scope,
	scopeFlag string,
	names []string,
) ([]rawSection, error) {
	seen := make(map[string]bool, len(names))

	for _, name := range names {
		if !scalarUserOptionName(name) {
			return nil, invalid("user option name")
		}

		if seen[name] {
			continue
		}

		seen[name] = true
		dst = append(dst, rawSection{
			kind:   rawSectionUserOption,
			index:  0,
			scope:  scope,
			name:   name,
			hidden: false,
			target: optionTarget{server: nil, h: zeroHandle, scope: 0},
			node:   leaf(command("show-options", scopeFlag, "-q", "--", name)),
		})
	}

	return dst, nil
}

func (s *Server) resolveReadOptionTarget(
	scope Scope,
	sess Session,
	win Window,
	pane Pane,
	g *guard,
) (optionTarget, *guard, error) {
	h, targetScope, hasHandle, err := selectOptionHandle(sess, win, pane)
	if err != nil {
		return optionTarget{}, nil, err
	}

	if hasHandle {
		nextG, mergeErr := s.mergeReadHandleGuard(g, h)
		if mergeErr != nil {
			return optionTarget{}, nil, mergeErr
		}

		return optionTarget{server: s, h: h, scope: targetScope}, nextG, nil
	}

	switch scope {
	case ScopeServer, ScopeGlobalSession, ScopeGlobalWindow:
		return optionTarget{server: s, h: zeroHandle, scope: scope}, g, nil
	case ScopeSession, ScopeWindow, ScopePane:
		return optionTarget{}, nil, ErrInvalidHandle
	default:
		return optionTarget{}, nil, invalid("option scope")
	}
}

func selectOptionHandle(sess Session, win Window, pane Pane) (handle, Scope, bool, error) {
	var (
		selected handle
		scope    Scope
		count    int
	)

	if sess.Valid() {
		selected, scope, count = sess.h, ScopeSession, count+1
	}

	if win.Valid() {
		selected, scope, count = win.h, ScopeWindow, count+1
	}

	if pane.Valid() {
		selected, scope, count = pane.h, ScopePane, count+1
	}

	if count > 1 {
		return zeroHandle, 0, false, invalid("option target handle")
	}

	return selected, scope, count == 1, nil
}

func (s *Server) validateHandle(h handle) error {
	if err := h.check(); err != nil {
		return err
	}

	if h.server.endpoint != s.endpoint {
		return ErrInvalidHandle
	}

	if h.server.lifetime != nil && s.lifetime != nil && h.server.lifetime != s.lifetime {
		return ErrInvalidHandle
	}

	if s.conn != nil && h.origin.valid() && h.origin.Generation != s.conn.generation {
		return ErrInvalidHandle
	}

	return s.validateBoundIdentity(h.origin)
}

func (s *Server) validateBoundIdentity(id ServerIdentity) error {
	if s.bound == nil || !s.bound.valid() || !id.valid() {
		return nil
	}

	if !id.sameDaemon(*s.bound) {
		return ErrInvalidHandle
	}

	if id.Generation != 0 && s.bound.Generation != 0 && id.Generation != s.bound.Generation {
		return ErrInvalidHandle
	}

	return nil
}

func (s *Server) mergeReadHandleGuard(g *guard, h handle) (*guard, error) {
	if err := s.validateHandle(h); err != nil {
		return nil, err
	}

	hg := h.guard()
	if hg == nil {
		return g, nil
	}

	if g == nil {
		return &guard{
			identity: hg.identity,
			links:    slices.Clone(hg.links),
			clients:  slices.Clone(hg.clients),
			panes:    slices.Clone(hg.panes),
		}, nil
	}

	if !g.identity.sameDaemon(hg.identity) {
		return nil, ErrInvalidHandle
	}

	return g, nil
}

func (s *Server) appendOptionReadSections(
	dst []rawSection,
	g *guard,
	opts []OptionReadRequest,
) ([]rawSection, *guard, error) {
	for i, req := range opts {
		if !validOptionName(req.Name) {
			return nil, nil, invalid("option name")
		}

		target, nextG, err := s.resolveReadOptionTarget(
			req.Scope,
			req.Session,
			req.Window,
			req.Pane,
			g,
		)
		if err != nil {
			return nil, nil, err
		}

		g = nextG

		localArgs := append(target.args(), "-q", "--", req.Name)
		effectiveArgs := append(target.args(), "-q", "-A", "--", req.Name)

		dst = append(
			dst,
			rawSection{
				kind:   rawSectionOptionLocal,
				index:  i,
				scope:  target.scope,
				name:   req.Name,
				hidden: false,
				target: target,
				node:   leaf(command("show-options", localArgs...)),
			},
			rawSection{
				kind:   rawSectionOptionEffective,
				index:  i,
				scope:  target.scope,
				name:   req.Name,
				hidden: false,
				target: target,
				node:   leaf(command("show-options", effectiveArgs...)),
			},
		)
	}

	return dst, g, nil
}

func (s *Server) appendOptionListSections(
	dst []rawSection,
	g *guard,
	lists []OptionListRequest,
) ([]rawSection, *guard, error) {
	for i, req := range lists {
		target, nextG, err := s.resolveReadOptionTarget(
			req.Scope,
			req.Session,
			req.Window,
			req.Pane,
			g,
		)
		if err != nil {
			return nil, nil, err
		}

		g = nextG

		args := target.args()
		if req.Options.Inherited {
			args = append(args, "-A")
		}

		if req.Options.Hooks {
			args = append(args, "-H")
		}

		dst = append(dst, rawSection{
			kind:   rawSectionOptionList,
			index:  i,
			scope:  target.scope,
			name:   "",
			hidden: false,
			target: target,
			node:   leaf(command("show-options", args...)),
		})
	}

	return dst, g, nil
}

func (s *Server) appendEnvironmentSections(
	dst []rawSection,
	g *guard,
	envs []EnvironmentReadRequest,
) ([]rawSection, *guard, error) {
	for i, req := range envs {
		var args []string

		switch {
		case req.Session.Valid():
			nextG, err := s.mergeReadHandleGuard(g, req.Session.h)
			if err != nil {
				return nil, nil, err
			}

			g = nextG
			args = []string{"-t", req.Session.h.id}
		case req.Scope == ScopeSession:
			return nil, nil, ErrInvalidHandle
		case req.Scope == ScopeServer || req.Scope == ScopeGlobalSession || req.Scope == 0:
			args = []string{"-g"}
		default:
			return nil, nil, invalid("environment scope")
		}

		if req.Options.Hidden {
			args = append(args, "-h")
		}

		args = append(args, "-s")

		dst = append(dst, rawSection{
			kind:   rawSectionEnvironment,
			index:  i,
			scope:  req.Scope,
			name:   "",
			hidden: req.Options.Hidden,
			target: optionTarget{server: nil, h: zeroHandle, scope: 0},
			node:   leaf(command("show-environment", args...)),
		})
	}

	return dst, g, nil
}

func (s *Server) splitReadChunks(
	requests []readRequest,
	rawSections []rawSection,
	rawBoundary string,
	g *guard,
) (readPlanChunks, error) {
	if s.conn != nil {
		return readPlanChunks{
			firstRequests: requests,
			extraRequests: nil,
			firstRaw:      rawSections,
			extraRaw:      nil,
		}, nil
	}

	probed := s.lifetime == nil
	fullPlan := buildReadPlanSections(probed, requests, rawSections, rawBoundary)

	fullSize, err := commandBytes(g, fullPlan.nodes)
	if err != nil {
		return readPlanChunks{}, err
	}

	if fullSize <= captureCommandBytes {
		return readPlanChunks{
			firstRequests: requests,
			extraRequests: nil,
			firstRaw:      rawSections,
			extraRaw:      nil,
		}, nil
	}

	depth := guardNestingDepth(g)

	firstReqs, restReqs, err := splitFirstRecordChunk(probed, requests, g, depth)
	if err != nil {
		return readPlanChunks{}, err
	}

	extraReqs, err := splitFollowUpRecordChunks(restReqs)
	if err != nil {
		return readPlanChunks{}, err
	}

	if len(rawSections) == 0 {
		return readPlanChunks{
			firstRequests: firstReqs,
			extraRequests: extraReqs,
			firstRaw:      nil,
			extraRaw:      nil,
		}, nil
	}

	return splitReadRawPart(probed, firstReqs, extraReqs, rawSections, rawBoundary, g, depth)
}

func splitReadRawPart(
	probed bool,
	firstReqs []readRequest,
	extraReqs [][]readRequest,
	rawSections []rawSection,
	rawBoundary string,
	g *guard,
	depth int,
) (readPlanChunks, error) {
	rawBoundaryNode := leaf(command("display-message", "-p", rawBoundary))

	followUpBoundaryCost, err := nodeChunkCost(1, rawBoundaryNode, captureCommandBytes)
	if err != nil {
		return readPlanChunks{}, err
	}

	if len(extraReqs) > 0 {
		extraRaw, rawErr := splitFollowUpRawChunks(rawSections, followUpBoundaryCost)
		if rawErr != nil {
			return readPlanChunks{}, rawErr
		}

		return readPlanChunks{
			firstRequests: firstReqs,
			extraRequests: extraReqs,
			firstRaw:      nil,
			extraRaw:      extraRaw,
		}, nil
	}

	firstBoundaryCost, err := nodeChunkCost(depth, rawBoundaryNode, captureCommandBytes)
	if err != nil {
		return readPlanChunks{}, err
	}

	firstRaw, remainingRaw, err := splitFirstRawChunk(
		probed,
		firstReqs,
		rawSections,
		rawBoundary,
		g,
		firstBoundaryCost,
	)
	if err != nil {
		return readPlanChunks{}, err
	}

	extraRaw, err := splitFollowUpRawChunks(remainingRaw, followUpBoundaryCost)
	if err != nil {
		return readPlanChunks{}, err
	}

	return readPlanChunks{
		firstRequests: firstReqs,
		extraRequests: nil,
		firstRaw:      firstRaw,
		extraRaw:      extraRaw,
	}, nil
}

func splitFirstRecordChunk(
	probed bool,
	requests []readRequest,
	g *guard,
	depth int,
) ([]readRequest, []readRequest, error) {
	if len(requests) == 0 {
		return nil, nil, nil
	}

	recBoundaryCost, err := nodeChunkCost(
		depth,
		leaf(command("display-message", "-p", readBoundary)),
		captureCommandBytes,
	)
	if err != nil {
		return nil, nil, err
	}

	var baseNodes []wireNode
	if probed {
		baseNodes = []wireNode{identityNode()}
	}

	used, err := commandBytes(g, baseNodes)
	if err != nil {
		return nil, nil, err
	}

	splitIdx := 0
	for splitIdx < len(requests) {
		cost, costErr := nodeChunkCost(depth, requests[splitIdx].node, captureCommandBytes)
		if costErr != nil {
			return nil, nil, costErr
		}

		step := cost
		if splitIdx > 0 {
			step += recBoundaryCost
		}

		if used+step > captureCommandBytes {
			break
		}

		used += step
		splitIdx++
	}

	if splitIdx == 0 {
		return nil, nil, ErrInputLimit
	}

	return requests[:splitIdx], requests[splitIdx:], nil
}

func splitFollowUpRecordChunks(remaining []readRequest) ([][]readRequest, error) {
	if len(remaining) == 0 {
		return nil, nil
	}

	boundaryCost, err := nodeChunkCost(
		1,
		leaf(command("display-message", "-p", readBoundary)),
		captureCommandBytes,
	)
	if err != nil {
		return nil, err
	}

	var extra [][]readRequest

	chunkStart := 0
	chunkUsed := readFollowUpReserve

	for i, req := range remaining {
		cost, costErr := nodeChunkCost(1, req.node, captureCommandBytes)
		if costErr != nil {
			return nil, costErr
		}

		step := cost + boundaryCost
		if readFollowUpReserve+step > captureCommandBytes {
			return nil, ErrInputLimit
		}

		if i > chunkStart && chunkUsed+step > captureCommandBytes {
			extra = append(extra, remaining[chunkStart:i])
			chunkStart = i
			chunkUsed = readFollowUpReserve
		}

		chunkUsed += step
	}

	if chunkStart < len(remaining) {
		extra = append(extra, remaining[chunkStart:])
	}

	return extra, nil
}

func splitFirstRawChunk(
	probed bool,
	requests []readRequest,
	rawSections []rawSection,
	rawBoundary string,
	g *guard,
	boundaryCost int,
) ([]rawSection, []rawSection, error) {
	basePlan := buildReadPlanSections(probed, requests, nil, rawBoundary)

	baseSize, err := commandBytes(g, basePlan.nodes)
	if err != nil {
		return nil, nil, err
	}

	depth := guardNestingDepth(g)
	splitIdx := 0
	used := baseSize

	for splitIdx < len(rawSections) {
		cost, costErr := nodeChunkCost(depth, rawSections[splitIdx].node, captureCommandBytes)
		if costErr != nil {
			return nil, nil, costErr
		}

		step := cost + boundaryCost
		if used+step > captureCommandBytes {
			break
		}

		used += step
		splitIdx++
	}

	first := rawSections[:splitIdx]
	if len(first) == 0 && len(requests) == 0 {
		return nil, nil, ErrInputLimit
	}

	return first, rawSections[splitIdx:], nil
}

func splitFollowUpRawChunks(remaining []rawSection, boundaryCost int) ([][]rawSection, error) {
	var extra [][]rawSection

	chunkStart := 0
	chunkUsed := readFollowUpReserve

	for i, sec := range remaining {
		cost, costErr := nodeChunkCost(1, sec.node, captureCommandBytes)
		if costErr != nil {
			return nil, costErr
		}

		step := cost + boundaryCost
		if readFollowUpReserve+step > captureCommandBytes {
			return nil, ErrInputLimit
		}

		if i > chunkStart && chunkUsed+step > captureCommandBytes {
			extra = append(extra, remaining[chunkStart:i])
			chunkStart = i
			chunkUsed = readFollowUpReserve
		}

		chunkUsed += step
	}

	if chunkStart < len(remaining) {
		extra = append(extra, remaining[chunkStart:])
	}

	return extra, nil
}

func (s *Server) runRecordReadChunk(
	ctx context.Context,
	label string,
	op *operation,
	requests []readRequest,
	info ServerInfo,
) ([][]rawRecord, error) {
	p := buildReadPlanSections(false, requests, nil, readBoundary)
	g := newGuard(info.Identity)

	r, err := s.execute(ctx, op, p, g, nil)
	if err != nil {
		return nil, err
	}

	rows, _, err := decodeReadListSections(r.Stdout, &info, requests, false)
	if err == nil {
		return rows, nil
	}

	if !errors.Is(err, wire.ErrRecord) {
		return nil, readError(label, err)
	}

	time.Sleep(retryBackoff)

	retried, retryErr := s.execute(ctx, op, p, g, nil)
	if retryErr != nil {
		return nil, readError(label, err)
	}

	retriedRows, _, decodeErr := decodeReadListSections(retried.Stdout, &info, requests, false)
	if decodeErr != nil {
		return nil, readError(label, err)
	}

	return retriedRows, nil
}

func (s *Server) runRawReadChunk(
	ctx context.Context,
	op *operation,
	sections []rawSection,
	rawBoundary string,
	identity ServerIdentity,
) ([][]byte, error) {
	nodes := make([]wireNode, 0, 2*len(sections)-1)
	for i, sec := range sections {
		if i > 0 {
			nodes = append(nodes, leaf(command("display-message", "-p", rawBoundary)))
		}

		nodes = append(nodes, sec.node)
	}

	p := plan{nodes: nodes, mode: replyRaw, allowStart: false}

	r, err := s.execute(ctx, op, p, newGuard(identity), nil)
	if err != nil {
		return nil, err
	}

	chunks, ok := splitLineBoundary(r.Stdout, rawBoundary, len(sections))
	if !ok {
		return nil, decodeError("read", "boundary", wire.ErrRecord)
	}

	return chunks, nil
}

func (s *Server) decodeReadResult(
	label string,
	info ServerInfo,
	request ReadRequest,
	requests []readRequest,
	rows [][]rawRecord,
	rawSections []rawSection,
	chunks [][]byte,
) (ReadResult, error) {
	out := ReadResult{
		Server:               info,
		Sessions:             nil,
		Windows:              nil,
		Links:                nil,
		Panes:                nil,
		Clients:              nil,
		Buffers:              nil,
		Records:              nil,
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
		Options:              nil,
		OptionLists:          nil,
		Environments:         nil,
	}

	if len(request.Records) > 0 {
		out.Records = make([]RecordSet, len(request.Records))
	}

	if err := s.decodeReadRecordSections(label, info, requests, rows, &out); err != nil {
		return ReadResult{}, err
	}

	if err := decodeReadRawSections(label, request, rawSections, chunks, &out); err != nil {
		return ReadResult{}, err
	}

	return out, nil
}

func (s *Server) decodeReadRecordSections(
	label string,
	info ServerInfo,
	requests []readRequest,
	rows [][]rawRecord,
	out *ReadResult,
) error {
	var err error

	for i, req := range requests {
		if req.recordIdx >= 0 {
			rowMaps := make([]map[string]string, len(rows[i]))
			for j, rec := range rows[i] {
				rowMaps[j] = rec.toMap()
			}

			out.Records[req.recordIdx] = RecordSet{
				Identity: info.Identity,
				Version:  info.Version,
				Rows:     rowMaps,
			}

			continue
		}

		if req.isBuffers {
			out.Buffers, err = s.decodeBuffers(label, rows[i], info.Identity)
			if err != nil {
				return err
			}

			continue
		}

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
			return err
		}
	}

	return nil
}

func decodeReadRawSections(
	label string,
	request ReadRequest,
	rawSections []rawSection,
	chunks [][]byte,
	out *ReadResult,
) error {
	if len(request.Options) > 0 {
		out.Options = make([]OptionValue[string], len(request.Options))
	}

	if len(request.OptionLists) > 0 {
		out.OptionLists = make([][]OptionEntry, len(request.OptionLists))
	}

	if len(request.Environments) > 0 {
		out.Environments = make([][]EnvironmentEntry, len(request.Environments))
	}

	for i, sec := range rawSections {
		if err := decodeOneRawSection(label, sec, chunks[i], out); err != nil {
			return err
		}
	}

	return nil
}

func decodeOneRawSection(
	label string,
	sec rawSection,
	chunk []byte,
	out *ReadResult,
) error {
	switch sec.kind {
	case rawSectionUserOption:
		val, err := decodeScalarOption(label, sec.name, chunk)
		if err != nil {
			return err
		}

		assignUserOption(out, sec.scope, sec.name, val)
	case rawSectionOptionLocal:
		val, err := decodeScalarOption(label, sec.name, chunk)
		if err != nil {
			return err
		}

		out.Options[sec.index].Local = val
		out.Options[sec.index].Origin = UnavailableValue[Scope]()
	case rawSectionOptionEffective:
		return decodeEffectiveOptionSection(label, sec, chunk, &out.Options[sec.index])
	case rawSectionOptionList:
		out.OptionLists[sec.index] = parseOptionList(chunk)
	case rawSectionEnvironment:
		entries, err := parseShellEnvironment(chunk, sec.hidden)
		if err != nil {
			return afterError(label, err)
		}

		out.Environments[sec.index] = entries
	}

	return nil
}

func decodeEffectiveOptionSection(
	label string,
	sec rawSection,
	chunk []byte,
	opt *OptionValue[string],
) error {
	val, err := decodeScalarOption(label, sec.name, chunk)
	if err != nil {
		return err
	}

	opt.Effective = val

	if a, ok := opt.Local.Get(); ok {
		if b, found := opt.Effective.Get(); !found || a != b {
			return afterError(label, ErrInconsistent)
		}

		opt.Origin = sec.target.localOrigin(sec.name)
	}

	return nil
}

func assignUserOption(out *ReadResult, scope Scope, name string, val Value[string]) {
	switch scope {
	case ScopeServer:
		if out.ServerUserOptions == nil {
			out.ServerUserOptions = make(map[string]Value[string])
		}

		out.ServerUserOptions[name] = val
	case ScopeGlobalSession:
		if out.GlobalSessionOptions == nil {
			out.GlobalSessionOptions = make(map[string]Value[string])
		}

		out.GlobalSessionOptions[name] = val
	case ScopeSession, ScopeGlobalWindow, ScopeWindow, ScopePane:
	}
}
