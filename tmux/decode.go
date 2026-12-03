package tmux

import (
	"strconv"
	"strings"
	"time"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

const (
	idxIdentityPID = iota
	idxIdentityStartTime
	idxIdentitySocketPath
	idxIdentityVersion
	idxIdentityFeature
)

const (
	idxSessionID = iota
	idxSessionName
	idxSessionPath
	idxSessionCreated
	idxSessionActivity
	idxSessionAttached
	idxSessionWindows
	idxSessionGroup
	idxSessionGrouped
)

const (
	idxWindowID = iota
	idxWindowName
	idxWindowWidth
	idxWindowHeight
	idxWindowPanes
	idxWindowLayout
	idxWindowZoomedFlag
	idxWindowSessionID
	idxWindowIndex
	idxWindowActive
	idxWindowFlags
)

const (
	idxPaneID = iota
	idxPaneWindowID
	idxPaneIndex
	idxPaneTitle
	idxPaneCurrentPath
	idxPaneCurrentCommand
	idxPanePID
	idxPaneTTY
	idxPaneWidth
	idxPaneHeight
	idxPaneLeft
	idxPaneTop
	idxPaneActive
	idxPaneHistorySize
	idxPaneAlternateOn
	idxPaneDead
	idxPaneDeadStatus
	idxPaneCursorX
	idxPaneCursorY
	idxPaneInMode
	idxPaneMode
	idxPaneSelectionPresent
	idxPaneSelectionStartX
	idxPaneSelectionStartY
	idxPaneSelectionEndX
	idxPaneSelectionEndY
	idxPaneRectangleToggle
	idxPaneScrollPosition
	idxPaneSessionID
	idxPaneSessionName
	idxPaneWindowName
	idxPaneWindowIndex
)

const (
	idxClientName = iota
	idxClientTTY
	idxClientPID
	idxClientCreated
	idxClientActivity
	idxClientWidth
	idxClientHeight
	idxClientSessionID
	idxClientControlMode
	idxClientReadOnly
	idxClientFlags
)

type recordDecoder struct {
	kind   string
	record rawRecord
	offset int
	//exhaustruct:optional
	err error
}

type paneContext struct {
	sessionID   Value[SessionID]
	sessionName Value[string]
	windowName  Value[string]
	windowIndex Value[int]
}

func (d *recordDecoder) fail(field string, err error) {
	if d.err == nil {
		d.err = decodeError(d.kind, field, err)
	}
}

func (d *recordDecoder) at(index int, field string) string {
	if d.record.raw == nil {
		pos := d.offset + index
		if pos < len(d.record.values) {
			return d.record.values[pos]
		}

		d.fail(field, wire.ErrRecord)

		return ""
	}

	v, ok := d.record.raw[field]
	if !ok {
		d.fail(field, wire.ErrRecord)
	}

	return v
}

func (d *recordDecoder) optionalAt(index int, field string) (string, bool) {
	if d.record.raw == nil {
		pos := d.offset + index
		if pos < len(d.record.values) {
			return d.record.values[pos], true
		}

		return "", false
	}

	v, ok := d.record.raw[field]

	return v, ok
}

func (d *recordDecoder) integerAt(index int, field string) int {
	v, err := strconv.Atoi(d.at(index, field))
	if err != nil {
		d.fail(field, wire.ErrRecord)
	}

	return v
}

func (d *recordDecoder) nonnegativeAt(index int, field string) int {
	v := d.integerAt(index, field)
	if v < 0 {
		d.fail(field, wire.ErrRecord)
	}

	return v
}

func (d *recordDecoder) optionalNonnegativeAt(index int, field string) int {
	s := d.at(index, field)
	if s == "" {
		return 0
	}

	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		d.fail(field, wire.ErrRecord)
		return 0
	}

	return v
}

func (d *recordDecoder) booleanAt(index int, field string) bool {
	v := d.at(index, field)
	if v != "0" && v != "1" {
		d.fail(field, wire.ErrRecord)
	}

	return v == "1"
}

func (d *recordDecoder) timestampAt(index int, field string) time.Time {
	n, err := strconv.ParseInt(d.at(index, field), 10, 64)
	if err != nil || n < 0 {
		d.fail(field, wire.ErrRecord)
	}

	return time.Unix(n, 0)
}

func parseRawRows(data []byte, fields []string, kind string) ([]rawRecord, error) {
	rows, err := wire.ParseRecords(data, len(fields))
	if err != nil {
		return nil, decodeError(kind, "record", err)
	}

	out := make([]rawRecord, len(rows))
	for i, row := range rows {
		out[i] = rawRecord{fields: fields, values: row}
	}

	return out, nil
}

func parseRaw(data []byte, fields []string, kind string) ([]map[string]string, error) {
	rows, err := wire.ParseRecords(data, len(fields))
	if err != nil {
		return nil, decodeError(kind, "record", err)
	}

	out := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, recordMap(fields, row))
	}

	return out, nil
}

func (s *Server) decodeIdentity(d *recordDecoder) ServerIdentity {
	id := ServerIdentity{
		Endpoint:       s.endpoint,
		PID:            d.nonnegativeAt(idxIdentityPID, "pid"),
		Started:        d.timestampAt(idxIdentityStartTime, "start_time"),
		ReportedSocket: d.at(idxIdentitySocketPath, "socket_path"),
		Generation:     0,
	}
	if s.conn != nil {
		id.Generation = s.conn.generation
	} else if s.bound != nil {
		id.Generation = s.bound.Generation
	}

	if !id.valid() {
		d.fail("identity", wire.ErrRecord)
	}

	return id
}

func (s *Server) decoderForRecord(
	rec rawRecord,
	kind string,
	expected *ServerIdentity,
) (*recordDecoder, ServerIdentity) {
	if rec.raw == nil && rec.identity != nil {
		d := &recordDecoder{kind: kind, record: rec, offset: 0}
		id := rec.identity.Identity

		if expected != nil && expected.valid() && !id.sameDaemon(*expected) {
			d.fail("identity", ErrServerChanged)
		}

		return d, id
	}

	d := &recordDecoder{kind: kind, record: rec, offset: 0}

	id := s.decodeIdentity(d)
	if expected != nil && expected.valid() && !id.sameDaemon(*expected) {
		d.fail("identity", ErrServerChanged)
	}

	if _, err := daemonVersion(d); err != nil {
		d.fail("version", err)
	}

	if rec.raw == nil {
		d.offset = len(schema.Identity)
	}

	return d, id
}

func (s *Server) newHandle(id string, kind ObjectKind, origin ServerIdentity) handle {
	return handle{
		server: s,
		origin: origin,
		id:     id,
		kind:   kind,
		client: clientCheck{name: "", pid: 0, created: 0},
	}
}

func (s *Server) decodeSession(m map[string]string, expected *ServerIdentity) (SessionInfo, error) {
	return s.decodeSessionRecord(rawRecord{raw: m}, expected)
}

func (s *Server) decodeSessionRecord(
	rec rawRecord,
	expected *ServerIdentity,
) (SessionInfo, error) {
	d, id := s.decoderForRecord(rec, "session", expected)

	sid := SessionID(d.at(idxSessionID, "session_id"))
	if !sid.Valid() {
		d.fail("session_id", wire.ErrRecord)
	}

	group := UnavailableValue[string]()
	if d.booleanAt(idxSessionGrouped, "session_grouped") {
		group = PresentValue(d.at(idxSessionGroup, "session_group"))
	}

	v := SessionInfo{
		rawRecord:   rec,
		ID:          sid,
		Name:        d.at(idxSessionName, "session_name"),
		Path:        d.at(idxSessionPath, "session_path"),
		Created:     d.timestampAt(idxSessionCreated, "session_created"),
		Activity:    d.timestampAt(idxSessionActivity, "session_activity"),
		Attached:    d.nonnegativeAt(idxSessionAttached, "session_attached"),
		WindowCount: d.nonnegativeAt(idxSessionWindows, "session_windows"),
		Group:       group,
		h:           s.newHandle(string(sid), ObjectKindSession, id),
	}

	if d.err != nil {
		return SessionInfo{}, d.err
	}

	return v, nil
}

func (s *Server) decodeWindow(
	m map[string]string,
	expected *ServerIdentity,
) (WindowInfo, WindowLinkInfo, error) {
	return s.decodeWindowRecord(rawRecord{raw: m}, expected)
}

func (s *Server) decodeWindowRecord(
	rec rawRecord,
	expected *ServerIdentity,
) (WindowInfo, WindowLinkInfo, error) {
	d, id := s.decoderForRecord(rec, "window", expected)

	wid := WindowID(d.at(idxWindowID, "window_id"))
	if !wid.Valid() {
		d.fail("window_id", wire.ErrRecord)
	}

	sid := SessionID(d.at(idxWindowSessionID, "session_id"))
	if !sid.Valid() {
		d.fail("session_id", wire.ErrRecord)
	}

	wname := d.at(idxWindowName, "window_name")
	wh := s.newHandle(string(wid), ObjectKindWindow, id)
	v := WindowInfo{
		rawRecord: rec,
		ID:        wid,
		Name:      wname,
		Width:     d.nonnegativeAt(idxWindowWidth, "window_width"),
		Height:    d.nonnegativeAt(idxWindowHeight, "window_height"),
		PaneCount: d.nonnegativeAt(idxWindowPanes, "window_panes"),
		Layout:    Layout(d.at(idxWindowLayout, "window_layout")),
		Zoomed:    d.booleanAt(idxWindowZoomedFlag, "window_zoomed_flag"),
		h:         wh,
	}

	windex := d.nonnegativeAt(idxWindowIndex, "window_index")
	l := WindowLinkInfo{
		rawRecord:  rec,
		SessionID:  sid,
		WindowID:   wid,
		WindowName: wname,
		Index:      windex,
		Active:     d.booleanAt(idxWindowActive, "window_active"),
		Flags:      d.at(idxWindowFlags, "window_flags"),
		link:       WindowLink{h: wh, session: sid, index: windex},
	}

	if d.err != nil {
		return WindowInfo{}, WindowLinkInfo{}, d.err
	}

	return v, l, nil
}

func (s *Server) decodePane(m map[string]string, expected *ServerIdentity) (PaneInfo, error) {
	return s.decodePaneRecord(rawRecord{raw: m}, expected)
}

func (s *Server) decodePaneRecord(rec rawRecord, expected *ServerIdentity) (PaneInfo, error) {
	d, id := s.decoderForRecord(rec, "pane", expected)

	paneID := PaneID(d.at(idxPaneID, "pane_id"))
	if !paneID.Valid() {
		d.fail("pane_id", wire.ErrRecord)
	}

	wid := WindowID(d.at(idxPaneWindowID, "window_id"))
	if !wid.Valid() {
		d.fail("window_id", wire.ErrRecord)
	}

	dead := d.booleanAt(idxPaneDead, "pane_dead")

	deadStatus := UnavailableValue[int]()
	if dead && d.at(idxPaneDeadStatus, "pane_dead_status") != "" {
		deadStatus = PresentValue(d.integerAt(idxPaneDeadStatus, "pane_dead_status"))
	}

	inMode := d.nonnegativeAt(idxPaneInMode, "pane_in_mode") > 0

	mode := PresentValue("")
	if inMode {
		mode = PresentValue(d.at(idxPaneMode, "pane_mode"))
	}

	selectionVal := decodePaneSelection(d, inMode)
	pCtx := decodePaneContext(d)

	v := PaneInfo{
		rawRecord:      rec,
		ID:             paneID,
		WindowID:       wid,
		SessionID:      pCtx.sessionID,
		SessionName:    pCtx.sessionName,
		WindowName:     pCtx.windowName,
		WindowIndex:    pCtx.windowIndex,
		Index:          d.nonnegativeAt(idxPaneIndex, "pane_index"),
		Title:          d.at(idxPaneTitle, "pane_title"),
		CurrentPath:    d.at(idxPaneCurrentPath, "pane_current_path"),
		CurrentCommand: d.at(idxPaneCurrentCommand, "pane_current_command"),
		PID:            d.optionalNonnegativeAt(idxPanePID, "pane_pid"),
		TTY:            d.at(idxPaneTTY, "pane_tty"),
		Width:          d.nonnegativeAt(idxPaneWidth, "pane_width"),
		Height:         d.nonnegativeAt(idxPaneHeight, "pane_height"),
		Left:           d.nonnegativeAt(idxPaneLeft, "pane_left"),
		Top:            d.nonnegativeAt(idxPaneTop, "pane_top"),
		Active:         d.booleanAt(idxPaneActive, "pane_active"),
		HistorySize:    d.nonnegativeAt(idxPaneHistorySize, "history_size"),
		Alternate:      d.booleanAt(idxPaneAlternateOn, "alternate_on"),
		Dead:           dead,
		DeadStatus:     deadStatus,
		Mode:           mode,
		Selection:      selectionVal,
		CursorX:        d.nonnegativeAt(idxPaneCursorX, "cursor_x"),
		CursorY:        d.nonnegativeAt(idxPaneCursorY, "cursor_y"),
		h:              s.newHandle(string(paneID), ObjectKindPane, id),
	}

	if d.err != nil {
		return PaneInfo{}, d.err
	}

	return v, nil
}

func decodePaneSelection(d *recordDecoder, inMode bool) Value[SelectionInfo] {
	selection := d.at(idxPaneSelectionPresent, "selection_present")
	if inMode && selection != "" && d.booleanAt(idxPaneSelectionPresent, "selection_present") {
		return PresentValue(SelectionInfo{
			StartX:         d.nonnegativeAt(idxPaneSelectionStartX, "selection_start_x"),
			StartY:         d.nonnegativeAt(idxPaneSelectionStartY, "selection_start_y"),
			EndX:           d.nonnegativeAt(idxPaneSelectionEndX, "selection_end_x"),
			EndY:           d.nonnegativeAt(idxPaneSelectionEndY, "selection_end_y"),
			Rectangle:      d.booleanAt(idxPaneRectangleToggle, "rectangle_toggle"),
			ScrollPosition: d.nonnegativeAt(idxPaneScrollPosition, "scroll_position"),
		})
	}

	return UnavailableValue[SelectionInfo]()
}

func decodePaneContext(d *recordDecoder) paneContext {
	paneCtx := paneContext{
		sessionID:   UnavailableValue[SessionID](),
		sessionName: UnavailableValue[string](),
		windowName:  UnavailableValue[string](),
		windowIndex: UnavailableValue[int](),
	}

	if sid := d.at(idxPaneSessionID, "session_id"); sid != "" {
		if !SessionID(sid).Valid() {
			d.fail("session_id", wire.ErrRecord)
		}

		paneCtx.sessionID = PresentValue(SessionID(sid))
	}

	if sname, ok := d.optionalAt(idxPaneSessionName, "session_name"); ok && sname != "" {
		paneCtx.sessionName = PresentValue(sname)
	}

	if wname, ok := d.optionalAt(idxPaneWindowName, "window_name"); ok && wname != "" {
		paneCtx.windowName = PresentValue(wname)
	}

	if windex, ok := d.optionalAt(idxPaneWindowIndex, "window_index"); ok && windex != "" {
		if idx, err := strconv.Atoi(windex); err == nil && idx >= 0 {
			paneCtx.windowIndex = PresentValue(idx)
		}
	}

	return paneCtx
}

func (s *Server) decodeClient(m map[string]string) (ClientInfo, error) {
	return s.decodeClientRecord(rawRecord{raw: m}, nil)
}

func (s *Server) decodeClientRecord(rec rawRecord, expected *ServerIdentity) (ClientInfo, error) {
	d, id := s.decoderForRecord(rec, "client", expected)

	cname := ClientName(d.at(idxClientName, "client_name"))
	if !cname.Valid() {
		d.fail("client_name", wire.ErrRecord)
	}

	flags := []string{}
	if f := d.at(idxClientFlags, "client_flags"); f != "" {
		flags = strings.Split(f, ",")
	}

	sessionID := UnavailableValue[SessionID]()

	if sid := d.at(idxClientSessionID, "session_id"); sid != "" {
		if !SessionID(sid).Valid() {
			d.fail("session_id", wire.ErrRecord)
		}

		sessionID = PresentValue(SessionID(sid))
	}

	cpid := d.nonnegativeAt(idxClientPID, "client_pid")
	created := d.timestampAt(idxClientCreated, "client_created")
	ch := s.newHandle(string(cname), ObjectKindClient, id)
	ch.client = clientCheck{name: cname, pid: cpid, created: created.Unix()}

	control := d.booleanAt(idxClientControlMode, "client_control_mode")
	dimension := func(index int, field string) int {
		// Control clients without terminal geometry may omit a dimension.
		if control && d.at(index, field) == "" {
			return 0
		}

		return d.nonnegativeAt(index, field)
	}
	v := ClientInfo{
		rawRecord: rec,
		Name:      cname,
		TTY:       d.at(idxClientTTY, "client_tty"),
		PID:       cpid,
		Created:   created,
		Activity:  d.timestampAt(idxClientActivity, "client_activity"),
		Width:     dimension(idxClientWidth, "client_width"),
		Height:    dimension(idxClientHeight, "client_height"),
		Control:   control,
		ReadOnly:  d.booleanAt(idxClientReadOnly, "client_readonly"),
		Flags:     flags,
		SessionID: sessionID,
		h:         ch,
	}

	if d.err != nil {
		return ClientInfo{}, d.err
	}

	return v, nil
}

func fieldsFor(kind ObjectKind) []string {
	switch kind {
	case ObjectKindSession:
		return schema.WithIdentity(schema.Session)
	case ObjectKindWindow, ObjectKindWindowLink:
		return schema.WithIdentity(schema.Window)
	case ObjectKindPane:
		return schema.WithIdentity(schema.Pane)
	case ObjectKindClient:
		return schema.WithIdentity(schema.Client)
	}

	return append([]string{}, schema.Identity...)
}
