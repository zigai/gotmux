package tmux

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

func paneFixture(s *Server) map[string]string {
	m := map[string]string{}
	for _, f := range schema.WithIdentity(schema.Pane) {
		m[f] = "0"
	}

	for _, f := range []string{
		"pane_title",
		"pane_current_path",
		"pane_current_command",
		"pane_tty",
		"pane_dead_status",
		"pane_mode",
		"selection_present",
	} {
		m[f] = ""
	}

	m["pid"] = "42"
	m["start_time"] = "100"
	m["socket_path"] = s.endpoint.String()
	m["version"] = "3.6"
	m["pane_id"] = "%7"
	m["window_id"] = "@2"
	m["session_id"] = "$0"
	m["session_name"] = "test"
	m["window_name"] = "win"
	m["window_index"] = "0"
	m["pane_active"] = "1"
	m["pane_width"] = "80"
	m["pane_height"] = "24"
	m["pane_title"] = "tabs\tnewline\n;#{pane_id}\xff"

	return m
}

func sessionFixture(s *Server) map[string]string {
	m := map[string]string{}
	for _, f := range schema.WithIdentity(schema.Session) {
		m[f] = "0"
	}

	for _, f := range []string{"session_path", "session_group"} {
		m[f] = ""
	}

	m["pid"] = "42"
	m["start_time"] = "100"
	m["socket_path"] = s.endpoint.String()
	m["version"] = "3.6"
	m["session_id"] = "$0"
	m["session_name"] = "unit-session"
	m["session_created"] = "100"
	m["session_activity"] = "100"
	m["session_attached"] = "1"
	m["session_windows"] = "1"
	m["session_grouped"] = "0"

	return m
}

func windowFixture(s *Server) map[string]string {
	m := map[string]string{}
	for _, f := range schema.WithIdentity(schema.Window) {
		m[f] = "0"
	}

	for _, f := range []string{"window_flags"} {
		m[f] = ""
	}

	m["pid"] = "42"
	m["start_time"] = "100"
	m["socket_path"] = s.endpoint.String()
	m["version"] = "3.6"
	m["window_id"] = "@2"
	m["session_id"] = "$0"
	m["window_name"] = "unit-window"
	m["window_width"] = "80"
	m["window_height"] = "24"
	m["window_panes"] = "1"
	m["window_layout"] = "bb62,80x24,0,0,1"
	m["window_zoomed_flag"] = "0"
	m["window_index"] = "0"
	m["window_active"] = "1"

	return m
}

func clientFixture(s *Server) map[string]string {
	m := map[string]string{}
	for _, f := range schema.WithIdentity(schema.Client) {
		m[f] = "0"
	}

	for _, f := range []string{"client_flags"} {
		m[f] = ""
	}

	m["pid"] = "42"
	m["start_time"] = "100"
	m["socket_path"] = s.endpoint.String()
	m["version"] = "3.6"
	m["client_name"] = "/dev/pts/1"
	m["client_tty"] = "/dev/pts/1"
	m["client_pid"] = "1234"
	m["client_created"] = "100"
	m["client_activity"] = "100"
	m["client_width"] = "80"
	m["client_height"] = "24"
	m["session_id"] = "$0"
	m["client_control_mode"] = "0"
	m["client_readonly"] = "0"

	return m
}

func TestRecordProvenanceAndRawOwnership(t *testing.T) {
	s := localServer(t)

	p, e := s.decodePane(paneFixture(s), nil)
	if e != nil {
		t.Fatal(e)
	}

	h := p.Handle()
	if !h.Valid() {
		t.Fatal("missing provenance")
	}

	p.ID = "%99"

	p.WindowID = "@99"
	if !p.Handle().Equal(h) || p.Handle().ID() != "%7" {
		t.Fatal("exported ID retargeted handle")
	}

	raw, _ := p.Raw("pane_title")
	raw[0] = 'x'

	again, _ := p.Raw("pane_title")
	if reflect.DeepEqual(raw, again) {
		t.Fatal("aliased raw")
	}

	if (PaneInfo{ID: "%7"}).Handle().Valid() {
		t.Fatal("manual record fabricated provenance")
	}

	mode, ok := p.Mode.Get()
	if !ok || mode != "" || p.Selection.State() != ValueStateUnavailable {
		t.Fatal("presence")
	}
}

func TestDecodeMalformedIsNotZero(t *testing.T) {
	for _, field := range []string{"pane_width", "pane_active", "pane_id", "version", "start_time"} {
		s := localServer(t)
		m := paneFixture(s)
		m[field] = "malformed"
		_, e := s.decodePane(m, nil)

		if _, ok := errors.AsType[*DecodeError](e); !ok {
			t.Fatalf("%s: %v", field, e)
		}
	}
}

func TestDecodeChangedDaemon(t *testing.T) {
	s := localServer(t)
	id := fixtureIdentity(s)
	m := paneFixture(s)
	m["pid"] = "43"

	_, e := s.decodePane(m, &id)
	if !errors.Is(e, ErrServerChanged) {
		t.Fatal(e)
	}
}

func TestDecodePaneModeStack(t *testing.T) {
	server := localServer(t)
	for _, count := range []string{"1", "2", "3"} {
		t.Run(count, func(t *testing.T) {
			raw := paneFixture(server)
			raw["pane_in_mode"] = count
			raw["pane_mode"] = "tree-mode"

			pane, err := server.decodePane(raw, nil)
			if err != nil {
				t.Fatal(err)
			}

			if mode, ok := pane.Mode.Get(); !ok || mode != "tree-mode" {
				t.Fatalf("mode = %q, present = %v", mode, ok)
			}
		})
	}

	for _, count := range []string{"-1", "invalid"} {
		raw := paneFixture(server)

		raw["pane_in_mode"] = count
		if _, err := server.decodePane(raw, nil); err == nil {
			t.Fatalf("accepted mode count %q", count)
		}
	}
}

func TestSelectionCoordinates(t *testing.T) {
	s := localServer(t)
	m := paneFixture(s)
	m["pane_in_mode"] = "1"
	m["pane_mode"] = "copy-mode"
	m["selection_present"] = "1"
	m["selection_start_y"] = "1000"
	m["selection_end_y"] = "1003"
	m["scroll_position"] = "20"

	p, e := s.decodePane(m, nil)
	if e != nil {
		t.Fatal(e)
	}

	sel, ok := p.Selection.Get()
	if !ok || sel.StartY != 1000 || sel.EndY != 1003 || sel.ScrollPosition != 20 {
		t.Fatal(sel)
	}
}

func TestSnapshotCopiesAndChurn(t *testing.T) {
	s := localServer(t)

	p, e := s.decodePane(paneFixture(s), nil)
	if e != nil {
		t.Fatal(e)
	}

	snap := Snapshot{
		panes:   []PaneInfo{p},
		clients: []ClientInfo{{Name: "x", Flags: []string{"read-only"}}},
	}
	snap.assess()

	if snap.Consistency != ConsistencyIncomplete || snap.MissingCount != 1 {
		t.Fatal(snap)
	}

	panes := snap.Panes()

	panes[0].ID = "%99"
	if snap.Panes()[0].ID != "%7" {
		t.Fatal("slice alias")
	}

	clients := snap.Clients()

	clients[0].Flags[0] = "changed"
	if snap.Clients()[0].Flags[0] != "read-only" {
		t.Fatal("nested alias")
	}

	if h, ok := snap.ResolvePane("%7"); !ok || !h.Equal(p.Handle()) {
		t.Fatal("resolve lost provenance")
	}

	refs := snap.MissingReferences()

	refs[0].Reason = "changed"
	if snap.MissingReferences()[0].Reason == "changed" {
		t.Fatal("reference alias")
	}
}

func TestSnapshotMissingDetailsBounded(t *testing.T) {
	var snap Snapshot
	for range 1000 {
		snap.panes = append(snap.panes, PaneInfo{ID: "%1", WindowID: "@999"})
	}

	snap.assess()

	if snap.MissingCount != 1000 || len(snap.MissingReferences()) != 128 {
		t.Fatal("unbounded missing references")
	}
}

func TestGuardWrap(t *testing.T) {
	s := localServer(t)
	g := &guard{
		identity: fixtureIdentity(s),
		links:    []linkCheck{{session: "$1", index: 0, window: "@2"}},
		clients:  nil,
	}
	p := g.wrap(emptyPlan(command("kill-pane", "-t", "%7")))

	argv, e := p.argv()
	if e != nil {
		t.Fatal(e)
	}

	combined := strings.Join(argv, " ")
	if argv[0] != "if-shell" || !strings.Contains(combined, "start_time") ||
		!strings.Contains(combined, "window_index") {
		t.Fatal(argv)
	}

	text, e := p.text()
	if e != nil {
		t.Fatal(e)
	}

	size, e := p.size(1 << 20)
	if e != nil || int64(len(text)) != size {
		t.Fatal(size, len(text), e)
	}
}

func TestGuardUnwrap(t *testing.T) {
	s := localServer(t)
	g := &guard{
		identity: fixtureIdentity(s),
		links:    []linkCheck{{session: "$1", index: 0, window: "@2"}},
		clients:  nil,
	}

	_, e := g.unwrap(Result{Stdout: []byte(guardServerChanged), Stderr: nil, ExitCode: 0}, nil)
	if !errors.Is(e, ErrServerChanged) || outcomeOf(e).Effect != EffectNotSent {
		t.Fatal(e)
	}

	r, e := g.unwrap(
		Result{Stdout: append([]byte(guardOK), []byte("payload\n")...), Stderr: nil, ExitCode: 0},
		nil,
	)
	if e != nil || string(r.Stdout) != "payload\n" {
		t.Fatal(r, e)
	}

	_, e = g.unwrap(Result{Stdout: nil, Stderr: nil, ExitCode: 0}, nil)
	if !errors.Is(e, ErrProtocol) {
		t.Fatal(e)
	}
}

func TestNestedCommandEncoding(t *testing.T) {
	s := localServer(t)
	want := `a"; kill-server ; "$HOME #{pane_id}`
	g := newGuard(fixtureIdentity(s))
	p := g.wrap(emptyPlan(command("send-keys", "-l", "--", want)))

	text, e := p.text()
	if e != nil {
		t.Fatal(e)
	}

	words, e := wire.ParseWords(strings.TrimSuffix(text, "\n"))
	if e != nil {
		t.Fatal(e)
	}

	branches, e := wire.SplitSequence(words[len(words)-2])
	if e != nil || len(branches) != 2 {
		t.Fatal(branches, e)
	}

	w, e := wire.ParseWords(branches[1])
	if e != nil || w[len(w)-1] != want {
		t.Fatal(w, e)
	}
}

func TestPresence(t *testing.T) {
	var z Value[string]
	if _, ok := z.Get(); ok || z.State() != ValueStateUnavailable {
		t.Fatal(z)
	}

	p := PresentValue("")
	if v, ok := p.Get(); !ok || v != "" || p.State() != ValueStatePresent {
		t.Fatal(p)
	}

	if UnsupportedValue[bool]().State() != ValueStateUnsupported {
		t.Fatal("unsupported")
	}
}

func TestCreationRecoveryUsesObjectIDNotPID(t *testing.T) {
	s := localServer(t)
	m := paneFixture(s)
	fields := fieldsFor(ObjectKindPane)

	values := make([]string, len(fields))
	for i, f := range fields {
		values[i] = m[f]
	}

	objects := recoverCreated(wire.EncodeRecord(values), ObjectKindPane)
	if len(objects) != 1 || objects[0].RawID != "%7" ||
		objects[0].Identity.State() != ValueStateUnavailable {
		t.Fatalf("%#v", objects)
	}
}

func TestProbeFailureDoesNotDispatchRequestedMutation(t *testing.T) {
	e := opError(
		"NewSession",
		&discoveryError{
			Err: &CommandError{
				Command: "",
				Result:  failedResult(),
				Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
				Timeout: TimeoutSourceNone,
				Err:     ErrNoServer,
			},
		},
	)
	if outcomeOf(e).Effect != EffectNotSent || !errors.Is(e, ErrNoServer) {
		t.Fatal(e)
	}
}

func TestDuplicateSessionRejectionHasNoCreatedObject(t *testing.T) {
	commandErr := &CommandError{
		Command: "new-session",
		Result:  Result{Stdout: nil, Stderr: []byte("duplicate session: fixture\n"), ExitCode: 1},
		Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
		Timeout: TimeoutSourceNone,
		Err:     ErrAlreadyExists,
	}
	err := creationError("NewSession", commandErr, nil, ObjectKindSession)

	got, ok := errors.AsType[*OperationError](err)
	if !ok || !errors.Is(err, ErrAlreadyExists) || got.Outcome.Effect != EffectRejected ||
		len(got.Outcome.Created) != 0 {
		t.Fatalf("duplicate creation = %#v, %v", got, err)
	}

	commandErr.Err = errors.Join(ErrAlreadyExists, context.Canceled)
	err = creationError("NewSession", commandErr, nil, ObjectKindSession)

	got, ok = errors.AsType[*OperationError](err)
	if !ok || got.Outcome.Effect != EffectUnknown {
		t.Fatalf("canceled duplicate creation = %#v, %v", got, err)
	}

	var prior CreatedObject

	prior.Kind = ObjectKindSession
	prior.RawID = "$99"
	commandErr.Err = ErrAlreadyExists
	commandErr.Outcome.Created = []CreatedObject{prior}
	err = creationError("NewSession", commandErr, nil, ObjectKindSession)

	got, ok = errors.AsType[*OperationError](err)
	if !ok || got.Outcome.Effect != EffectUnknown || len(got.Outcome.Created) != 1 ||
		got.Outcome.Created[0].RawID != prior.RawID {
		t.Fatalf("duplicate with prior creation = %#v, %v", got, err)
	}
}

func TestQueryFieldsDeduplication(t *testing.T) {
	base := []string{"pid", "start_time", "socket_path", "version"}
	extra := []string{"socket_path", "session_id", "pid", "custom_field"}

	fields, err := queryFields(base, extra)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []string{
		"pid",
		"start_time",
		"socket_path",
		"version",
		"session_id",
		"custom_field",
	}
	if len(fields) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, fields)
	}

	for i, f := range expected {
		if fields[i] != f {
			t.Fatalf("at %d: expected %s, got %s", i, f, fields[i])
		}
	}
}

func TestQueryFieldCountLimit(t *testing.T) {
	base := fieldsFor(ObjectKindPane)

	extra := make([]string, 0, wire.MaxRecordFields-len(base)+1)
	for index := range wire.MaxRecordFields - len(base) {
		extra = append(extra, "extra_"+strconv.Itoa(index))
	}

	fields, err := queryFields(base, extra)
	if err != nil || len(fields) != wire.MaxRecordFields {
		t.Fatalf("maximum field count: %d, %v", len(fields), err)
	}

	extra = append(extra, "overflow")
	if _, err := queryFields(base, extra); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("excess fields: %v", err)
	}
}

func TestUnprobedHandles(t *testing.T) {
	s := localServer(t)

	p, err := s.PaneHandle("%42")
	if err != nil || !p.Valid() || p.ID() != "%42" {
		t.Fatalf("pane handle: %v %v", p, err)
	}

	sess, err := s.SessionHandle("$1")
	if err != nil || !sess.Valid() || sess.ID() != "$1" {
		t.Fatalf("session handle: %v %v", sess, err)
	}

	w, err := s.WindowHandle("@3")
	if err != nil || !w.Valid() || w.ID() != "@3" {
		t.Fatalf("window handle: %v %v", w, err)
	}

	testInvalidUnprobedHandles(t, s)
}

func testInvalidUnprobedHandles(t *testing.T, s *Server) {
	t.Helper()

	if _, err := s.PaneHandle("invalid"); err == nil {
		t.Fatal("expected error on invalid pane ID")
	}

	if _, err := s.SessionHandle("invalid"); err == nil {
		t.Fatal("expected error on invalid session ID")
	}

	if _, err := s.WindowHandle("invalid"); err == nil {
		t.Fatal("expected error on invalid window ID")
	}
}

func TestSnapshotResolveEmpty(t *testing.T) {
	var snap Snapshot

	w, ok := snap.ResolveWindow("@1")
	if ok || w.Valid() {
		t.Fatalf("expected empty snapshot window resolution to fail, got ok=%v, w=%v", ok, w)
	}

	sess, ok := snap.ResolveSession("$0")
	if ok || sess.Valid() {
		t.Fatalf("expected empty snapshot session resolution to fail, got ok=%v, sess=%v", ok, sess)
	}

	c, ok := snap.ResolveClient("/dev/pts/1")
	if ok || c.Valid() {
		t.Fatalf("expected empty snapshot client resolution to fail, got ok=%v, c=%v", ok, c)
	}
}

func assertResolvedWindow(
	t *testing.T,
	snap Snapshot,
	id WindowID,
	want Window,
	origin ServerIdentity,
) {
	t.Helper()

	w, ok := snap.ResolveWindow(id)
	if !ok || !w.Valid() || w.ID() != id || !w.Equal(want) || !w.ServerIdentity().Equal(origin) {
		t.Fatalf("unexpected window resolution: ok=%v, handle=%v", ok, w)
	}

	wInfo, ok := snap.Window(id)
	if !ok || !wInfo.Handle().Equal(w) {
		t.Fatalf("snapshot.Window mismatch: ok=%v, info=%v", ok, wInfo)
	}
}

func assertResolvedSession(
	t *testing.T,
	snap Snapshot,
	id SessionID,
	want Session,
	origin ServerIdentity,
) {
	t.Helper()

	sess, ok := snap.ResolveSession(id)
	if !ok || !sess.Valid() || sess.ID() != id || !sess.Equal(want) ||
		!sess.ServerIdentity().Equal(origin) {
		t.Fatalf("unexpected session resolution: ok=%v, handle=%v", ok, sess)
	}

	sInfo, ok := snap.Session(id)
	if !ok || !sInfo.Handle().Equal(sess) {
		t.Fatalf("snapshot.Session mismatch: ok=%v, info=%v", ok, sInfo)
	}
}

func assertResolvedClient(
	t *testing.T,
	snap Snapshot,
	name ClientName,
	want Client,
	origin ServerIdentity,
) {
	t.Helper()

	c, ok := snap.ResolveClient(name)
	if !ok || !c.Valid() || c.Name() != name || !c.Equal(want) ||
		!c.ServerIdentity().Equal(origin) {
		t.Fatalf("unexpected client resolution: ok=%v, handle=%v", ok, c)
	}

	cInfo, ok := snap.Client(name)
	if !ok || !cInfo.Handle().Equal(c) {
		t.Fatalf("snapshot.Client mismatch: ok=%v, info=%v", ok, cInfo)
	}
}

func assertResolveMissing[K ~string, V interface{ Valid() bool }](
	t *testing.T,
	resolve func(K) (V, bool),
	keys []K,
) {
	t.Helper()

	for _, k := range keys {
		v, ok := resolve(k)
		if ok || v.Valid() {
			t.Fatalf("expected missing resolution for %q to fail, got ok=%v, handle=%v", k, ok, v)
		}
	}
}

func TestSnapshotResolveSuccessAndProvenance(t *testing.T) {
	s := localServer(t)

	sessRecord, err := s.decodeSession(sessionFixture(s), nil)
	if err != nil {
		t.Fatal(err)
	}

	winRecord, _, err := s.decodeWindow(windowFixture(s), nil)
	if err != nil {
		t.Fatal(err)
	}

	clientRecord, err := s.decodeClient(clientFixture(s))
	if err != nil {
		t.Fatal(err)
	}

	expectedOrigin := fixtureIdentity(s)

	snap := Snapshot{
		sessions: []SessionInfo{sessRecord},
		windows:  []WindowInfo{winRecord},
		clients:  []ClientInfo{clientRecord},
	}

	assertResolvedWindow(t, snap, "@2", winRecord.Handle(), expectedOrigin)
	assertResolvedSession(t, snap, "$0", sessRecord.Handle(), expectedOrigin)
	assertResolvedClient(t, snap, "/dev/pts/1", clientRecord.Handle(), expectedOrigin)
}

func TestSnapshotResolveMissing(t *testing.T) {
	s := localServer(t)

	sessRecord, err := s.decodeSession(sessionFixture(s), nil)
	if err != nil {
		t.Fatal(err)
	}

	winRecord, _, err := s.decodeWindow(windowFixture(s), nil)
	if err != nil {
		t.Fatal(err)
	}

	clientRecord, err := s.decodeClient(clientFixture(s))
	if err != nil {
		t.Fatal(err)
	}

	snap := Snapshot{
		sessions: []SessionInfo{sessRecord},
		windows:  []WindowInfo{winRecord},
		clients:  []ClientInfo{clientRecord},
	}

	assertResolveMissing(t, snap.ResolveWindow, []WindowID{"@999", ""})
	assertResolveMissing(t, snap.ResolveSession, []SessionID{"$999", ""})
	assertResolveMissing(t, snap.ResolveClient, []ClientName{"/dev/pts/nonexistent", ""})
}

func TestResolveClientEqualityRecyclingAndDaemonIsolation(t *testing.T) {
	s1 := localServer(t)

	c1, err := s1.decodeClient(clientFixture(s1))
	if err != nil {
		t.Fatal(err)
	}

	h1 := c1.Handle()

	mDiffPID := clientFixture(s1)
	mDiffPID["client_pid"] = "9999"

	cDiffPID, err := s1.decodeClient(mDiffPID)
	if err != nil {
		t.Fatal(err)
	}

	if h1.Equal(cDiffPID.Handle()) {
		t.Fatal("expected different client PID to break handle equality")
	}

	mDiffCreated := clientFixture(s1)
	mDiffCreated["client_created"] = "500"

	cDiffCreated, err := s1.decodeClient(mDiffCreated)
	if err != nil {
		t.Fatal(err)
	}

	if h1.Equal(cDiffCreated.Handle()) {
		t.Fatal("expected different client creation timestamp to break handle equality")
	}

	s2 := localServer(t)
	mDiffDaemon := clientFixture(s2)

	cDiffDaemon, err := s2.decodeClient(mDiffDaemon)
	if err != nil {
		t.Fatal(err)
	}

	if h1.Equal(cDiffDaemon.Handle()) {
		t.Fatal("expected different daemon origin to break handle equality")
	}
}

func TestOptionalNonnegativeDecoder(t *testing.T) {
	d := &recordDecoder{
		kind: "pane",
		record: rawRecord{
			raw: map[string]string{
				"empty":    "",
				"valid":    "42",
				"zero":     "0",
				"negative": "-5",
				"bad":      "notanumber",
			},
		},
		err: nil,
	}

	if val := d.optionalNonnegativeAt(0, "empty"); val != 0 || d.err != nil {
		t.Errorf("expected 0 with no error on empty string, got %d, err=%v", val, d.err)
	}

	if val := d.optionalNonnegativeAt(0, "valid"); val != 42 || d.err != nil {
		t.Errorf("expected 42 with no error, got %d, err=%v", val, d.err)
	}

	if val := d.optionalNonnegativeAt(0, "zero"); val != 0 || d.err != nil {
		t.Errorf("expected 0 with no error, got %d, err=%v", val, d.err)
	}

	_ = d.optionalNonnegativeAt(0, "negative")

	if d.err == nil {
		t.Error("expected error on negative number")
	}

	d.err = nil

	_ = d.optionalNonnegativeAt(0, "bad")

	if d.err == nil {
		t.Error("expected error on non-numeric string")
	}
}

func TestRecordSetRejectsMalformedData(t *testing.T) {
	s := localServer(t)
	header := wire.EncodeRecord([]string{"42", "100", s.Endpoint().String(), "3.6", "1048576"})

	req, err := recordQueryRequest(
		RecordQuery{Kind: ObjectKindPane, Fields: []string{"pane_id"}, Filter: ""},
	)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		data []byte
	}{
		{name: "missing identity", data: wire.EncodeRecord([]string{"%1"})},
		{
			name: "extra identity field",
			data: wire.EncodeRecord(
				[]string{"42", "100", s.Endpoint().String(), "3.6", "1048576", "extra"},
			),
		},
		{
			name: "invalid identity",
			data: wire.EncodeRecord([]string{"0", "100", s.Endpoint().String(), "3.6", "1048576"}),
		},
		{name: "torn identity", data: header[:len(header)-1]},
		{
			name: "wrong row count",
			data: append(
				append([]byte{}, header...),
				wire.EncodeRecord([]string{"%1", "extra"})...,
			),
		},
		{name: "torn row", data: append(append([]byte{}, header...), []byte("TGO1:1:2:%")...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, rows, err := s.decodeRead(tc.data, true, []readRequest{req})
			if _, ok := errors.AsType[*DecodeError](err); !ok {
				t.Fatalf("expected decode error, got %+v, %+v, %v", info, rows, err)
			}

			if rows != nil || !info.Identity.isZero() {
				t.Fatalf("partial result returned: %+v, %+v", info, rows)
			}
		})
	}
}

func TestQueryRecordsRejectsInvalidSelection(t *testing.T) {
	s := localServer(t)

	cases := []struct {
		name  string
		query RecordQuery
	}{
		{name: "empty fields", query: RecordQuery{Kind: ObjectKindPane, Fields: nil, Filter: ""}},
		{
			name:  "expression instead of name",
			query: RecordQuery{Kind: ObjectKindPane, Fields: []string{"#{pane_id}"}, Filter: ""},
		},
		{
			name: "unknown kind",
			query: RecordQuery{
				Kind:   ObjectKind("unknown"),
				Fields: []string{"pane_id"},
				Filter: "",
			},
		},
		{
			name: "window link kind",
			query: RecordQuery{
				Kind:   ObjectKindWindowLink,
				Fields: []string{"window_id"},
				Filter: "",
			},
		},
		{
			name:  "nul filter",
			query: RecordQuery{Kind: ObjectKindPane, Fields: []string{"pane_id"}, Filter: "\x00"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.QueryRecords(t.Context(), tc.query)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("expected invalid argument, got %v", err)
			}
		})
	}
}

func buildPositionalRawRecord(fields []string, byName map[string]string) rawRecord {
	values := make([]string, len(fields))
	for i, name := range fields {
		values[i] = byName[name]
	}

	return rawRecord{fields: fields, values: values}
}

func TestDecodeSchemaWireRows(t *testing.T) {
	s := localServer(t)

	idRec := buildPositionalRawRecord(schema.Identity, map[string]string{
		"pid":                  "777",
		"start_time":           "1700000123",
		"socket_path":          s.endpoint.String(),
		"version":              "3.7vendor",
		schema.FeatureEvidence: "1",
	})

	info, err := s.serverInfoRecord(idRec)
	if err != nil {
		t.Fatalf("serverInfoRecord: %v", err)
	}

	if info.Identity.PID != 777 || info.Identity.Started.Unix() != 1700000123 ||
		info.Version.Raw != "3.7vendor" {
		t.Fatalf("ServerInfo = %+v", info)
	}

	t.Run("session", func(t *testing.T) {
		rec := buildPositionalRawRecord(schema.Session, map[string]string{
			"session_id":       "$11",
			"session_name":     "alpha",
			"session_path":     "/work/alpha",
			"session_created":  "1700000201",
			"session_activity": "1700000202",
			"session_attached": "3",
			"session_windows":  "4",
			"session_group":    "grp-a",
			"session_grouped":  "1",
		})
		rec.identity = &info

		got, decErr := s.decodeSessionRecord(rec, &info.Identity)
		if decErr != nil {
			t.Fatal(decErr)
		}

		group, hasGroup := got.Group.Get()
		if got.ID != "$11" || got.Name != "alpha" || got.Path != "/work/alpha" ||
			got.Created.Unix() != 1700000201 || got.Activity.Unix() != 1700000202 ||
			got.Attached != 3 || got.WindowCount != 4 || !hasGroup || group != "grp-a" {
			t.Fatalf("SessionInfo = %+v", got)
		}
	})

	t.Run("window", func(t *testing.T) {
		rec := buildPositionalRawRecord(schema.Window, map[string]string{
			"window_id":          "@12",
			"window_name":        "editor",
			"window_width":       "121",
			"window_height":      "41",
			"window_panes":       "5",
			"window_layout":      "abcd,121x41,0,0,1",
			"window_zoomed_flag": "1",
			"session_id":         "$11",
			"window_index":       "6",
			"window_active":      "1",
			"window_flags":       "*Z",
		})
		rec.identity = &info

		win, link, decErr := s.decodeWindowRecord(rec, &info.Identity)
		if decErr != nil {
			t.Fatal(decErr)
		}

		if win.ID != "@12" || win.Name != "editor" || win.Width != 121 || win.Height != 41 ||
			win.PaneCount != 5 || string(win.Layout) != "abcd,121x41,0,0,1" || !win.Zoomed {
			t.Fatalf("WindowInfo = %+v", win)
		}

		if link.SessionID != "$11" || link.WindowID != "@12" || link.Index != 6 ||
			!link.Active || link.Flags != "*Z" {
			t.Fatalf("WindowLinkInfo = %+v", link)
		}
	})

	t.Run("client", func(t *testing.T) {
		rec := buildPositionalRawRecord(schema.Client, map[string]string{
			"client_name":         "/dev/pts/9",
			"client_tty":          "/dev/pts/9",
			"client_pid":          "8888",
			"client_created":      "1700000301",
			"client_activity":     "1700000302",
			"client_width":        "132",
			"client_height":       "43",
			"session_id":          "$11",
			"client_control_mode": "1",
			"client_readonly":     "1",
			"client_flags":        "focused,utf8",
		})
		rec.identity = &info

		got, decErr := s.decodeClientRecord(rec, &info.Identity)
		if decErr != nil {
			t.Fatal(decErr)
		}

		sid, hasSID := got.SessionID.Get()
		if got.Name != "/dev/pts/9" || got.TTY != "/dev/pts/9" || got.PID != 8888 ||
			got.Created.Unix() != 1700000301 || got.Activity.Unix() != 1700000302 ||
			got.Width != 132 || got.Height != 43 || !hasSID || sid != "$11" ||
			!got.Control || !got.ReadOnly || !reflect.DeepEqual(got.Flags, []string{"focused", "utf8"}) {
			t.Fatalf("ClientInfo = %+v", got)
		}
	})

	t.Run("pane", func(t *testing.T) {
		rec := buildPositionalRawRecord(schema.Pane, map[string]string{
			"pane_id":              "%13",
			"window_id":            "@12",
			"pane_index":           "2",
			"pane_title":           "shell-title",
			"pane_current_path":    "/work/pane",
			"pane_current_command": "zsh",
			"pane_pid":             "9999",
			"pane_tty":             "/dev/pts/13",
			"pane_width":           "91",
			"pane_height":          "31",
			"pane_left":            "7",
			"pane_top":             "8",
			"pane_active":          "1",
			"history_size":         "250",
			"alternate_on":         "1",
			"pane_dead":            "1",
			"pane_dead_status":     "17",
			"cursor_x":             "14",
			"cursor_y":             "15",
			"pane_in_mode":         "1",
			"pane_mode":            "copy-mode",
			"selection_present":    "1",
			"selection_start_x":    "1",
			"selection_start_y":    "2",
			"selection_end_x":      "3",
			"selection_end_y":      "4",
			"rectangle_toggle":     "1",
			"scroll_position":      "25",
			"session_id":           "$11",
			"session_name":         "alpha",
			"window_name":          "editor",
			"window_index":         "6",
		})
		rec.identity = &info

		got, decErr := s.decodePaneRecord(rec, &info.Identity)
		if decErr != nil {
			t.Fatal(decErr)
		}

		deadStatus, hasDeadStatus := got.DeadStatus.Get()
		mode, hasMode := got.Mode.Get()
		sel, hasSel := got.Selection.Get()
		sid, _ := got.SessionID.Get()
		sname, _ := got.SessionName.Get()
		wname, _ := got.WindowName.Get()
		widx, _ := got.WindowIndex.Get()

		if got.ID != "%13" || got.WindowID != "@12" || got.Index != 2 ||
			got.Title != "shell-title" || got.CurrentPath != "/work/pane" ||
			got.CurrentCommand != "zsh" || got.PID != 9999 || got.TTY != "/dev/pts/13" ||
			got.Width != 91 || got.Height != 31 || got.Left != 7 || got.Top != 8 ||
			!got.Active || got.HistorySize != 250 || !got.Alternate || !got.Dead ||
			!hasDeadStatus || deadStatus != 17 || got.CursorX != 14 || got.CursorY != 15 ||
			!hasMode || mode != "copy-mode" || !hasSel || sel.StartX != 1 || sel.StartY != 2 ||
			sel.EndX != 3 || sel.EndY != 4 || !sel.Rectangle || sel.ScrollPosition != 25 ||
			sid != "$11" || sname != "alpha" || wname != "editor" || widx != 6 {
			t.Fatalf("PaneInfo = %+v", got)
		}
	})
}

func TestResolveEndpointMatchesNew(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "socket_path",
			cfg:  Config{SocketPath: dir + "/sock", Env: []string{}},
		},
		{
			name: "socket_name_with_tmpdir",
			cfg:  Config{SocketName: "work", Env: []string{"TMUX_TMPDIR=" + dir}},
		},
		{
			name: "tmux_env",
			cfg:  Config{Env: []string{"TMUX=" + dir + "/fromenv,42,0"}},
		},
		{
			name: "default_socket",
			cfg:  Config{Env: []string{}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep, err := ResolveEndpoint(tc.cfg)
			if err != nil {
				t.Fatalf("ResolveEndpoint: %v", err)
			}

			sCfg := tc.cfg
			sCfg.Binary = "/bin/sh"

			srv, err := New(sCfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			if ep != srv.Endpoint() {
				t.Fatalf("ResolveEndpoint = %+v, New().Endpoint() = %+v", ep, srv.Endpoint())
			}
		})
	}
}
