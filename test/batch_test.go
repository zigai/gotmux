//go:build integration

package test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
)

func TestBatchMutationsAndReadOptions(t *testing.T) {
	t.Parallel()

	srv, sess, ctx := apiFixture(t)

	win2, err := sess.NewWindow(ctx, tmux.NewWindowOptions{Name: "second"})
	if err != nil {
		t.Fatal(err)
	}

	panes, err := win2.Window().Panes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	splitPane, err := panes[0].Handle().Split(ctx, tmux.SplitOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Switch back to window 0 so the batch actually changes both window and pane.
	links, err := sess.Windows(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := links[0].Window().Select(ctx); err != nil {
		t.Fatal(err)
	}

	payload := `[{"paneId":"%1","note":"hello; #world"}]`
	if err := srv.Batch().
		GuardServer(sess.ServerIdentity()).
		SelectWindow(win2.Window(), tmux.SelectWindowOptions{}).
		SelectPane(splitPane, tmux.SelectPaneOptions{}).
		SetServerUserOption("@batch_srv", "server val").
		SetGlobalSessionUserOption("@batch_json", payload).
		SetGlobalSessionUserOption("@batch_empty", "").
		Run(ctx); err != nil {
		t.Fatalf("Batch.Run: %v", err)
	}

	read, err := srv.Read(ctx, tmux.ReadRequest{
		Sessions:             tmux.PresentValue(tmux.QueryOptions{}),
		Panes:                tmux.PresentValue(tmux.QueryOptions{}),
		ServerUserOptions:    []string{"@batch_srv", "@batch_missing", "@batch_srv"},
		GlobalSessionOptions: []string{"@batch_json", "@batch_empty", "@batch_unset"},
	})
	if err != nil {
		t.Fatalf("Server.Read: %v", err)
	}

	if len(read.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(read.Sessions))
	}

	if got, ok := read.ServerUserOptions["@batch_srv"].Get(); !ok || got != "server val" {
		t.Fatalf("@batch_srv = (%q, %v), want (server val, true)", got, ok)
	}

	if _, ok := read.ServerUserOptions["@batch_missing"].Get(); ok {
		t.Fatalf("@batch_missing should be unavailable")
	}

	if got, ok := read.GlobalSessionOptions["@batch_json"].Get(); !ok || got != payload {
		t.Fatalf("@batch_json = (%q, %v), want (%q, true)", got, ok, payload)
	}

	if got, ok := read.GlobalSessionOptions["@batch_empty"].Get(); !ok || got != "" {
		t.Fatalf("@batch_empty = (%q, %v), want (\"\", true)", got, ok)
	}

	if _, ok := read.GlobalSessionOptions["@batch_unset"].Get(); ok {
		t.Fatalf("@batch_unset should be unavailable")
	}

	assertPaneFocus(t, ctx, splitPane, panes[0].Handle())

	// Unset via batch and verify options-only Read.
	if err := srv.Batch().
		UnsetServerUserOption("@batch_srv").
		UnsetGlobalSessionUserOption("@batch_json").
		Run(ctx); err != nil {
		t.Fatalf("Batch.Run unset: %v", err)
	}

	optOnly, err := srv.Read(ctx, tmux.ReadRequest{
		ServerUserOptions:    []string{"@batch_srv"},
		GlobalSessionOptions: []string{"@batch_json"},
	})
	if err != nil {
		t.Fatalf("Server.Read options-only: %v", err)
	}

	if _, ok := optOnly.ServerUserOptions["@batch_srv"].Get(); ok {
		t.Fatalf("@batch_srv should be unset")
	}

	if _, ok := optOnly.GlobalSessionOptions["@batch_json"].Get(); ok {
		t.Fatalf("@batch_json should be unset")
	}
}

func TestBatchControlModeAndServerRestartGuard(t *testing.T) {
	t.Parallel()

	srv, sess, ctx := apiFixture(t)

	conn, err := srv.OpenControl(ctx, sess.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatalf("OpenControl: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if err := conn.Server().Batch().
		SetGlobalSessionUserOption("@ctrl_opt", "from-control").
		Run(ctx); err != nil {
		t.Fatalf("control Batch.Run: %v", err)
	}

	// Server.Read with user options rejects control transport explicitly.
	if _, err := conn.Server().Read(ctx, tmux.ReadRequest{
		GlobalSessionOptions: []string{"@ctrl_opt"},
	}); !errors.Is(err, tmux.ErrTransportUnsupported) {
		t.Fatalf("control Read with options err = %v, want ErrTransportUnsupported", err)
	}

	opt, err := srv.GlobalSessionOptions().User(ctx, "@ctrl_opt")
	if err != nil {
		t.Fatalf("GlobalSessionOptions.User: %v", err)
	}

	if got, ok := opt.Effective.Get(); !ok || got != "from-control" {
		t.Fatalf("@ctrl_opt = (%q, %v), want (from-control, true)", got, ok)
	}

	// Verify GuardServer fails with ErrServerChanged if daemon restarts.
	staleID := sess.ServerIdentity()
	_ = conn.Close()

	killDaemon(t, staleID.PID)

	replacement, _ := startReplacementDaemon(t, ctx, staleID)

	err = replacement.Batch().
		GuardServer(staleID).
		SetGlobalSessionUserOption("@should_not_apply", "yes").
		Run(ctx)
	if !errors.Is(err, tmux.ErrServerChanged) {
		t.Fatalf("restarted server Batch.Run err = %v, want ErrServerChanged", err)
	}
}

func TestIntegrationExpandedBatchAndRead(t *testing.T) {
	t.Parallel()

	srv, sess, ctx := apiFixture(t)

	links, err := sess.Windows(ctx)
	if err != nil || len(links) == 0 {
		t.Fatalf("Windows = %v, %v", links, err)
	}

	win := links[0].Window()

	panes, err := win.Panes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Panes = %v, %v", panes, err)
	}

	paneInfo := panes[0]
	pane := paneInfo.Handle()

	buf, err := tmux.NamedBuffer("batch-io")
	if err != nil {
		t.Fatal(err)
	}

	multilineEnv := "line1\nTGO1:0:\nline2"

	if err := srv.Batch().
		GuardPane(paneInfo).
		SetSessionUserOption(sess, "@s_opt", "sess-val").
		SetWindowUserOption(win, "@w_opt", "win-val").
		SetPaneUserOption(pane, "@p_opt", "pane-val").
		SetServerEnvironment("BATCH_GLOBAL", multilineEnv).
		SetSessionEnvironment(sess, "BATCH_SESS", "session-env-val").
		SetPaneTitle(pane, "batch-title").
		WriteBuffer(buf, []byte("buffer-payload")).
		Run(ctx); err != nil {
		t.Fatalf("expanded Batch.Run: %v", err)
	}

	res, err := srv.Read(ctx, tmux.ReadRequest{
		Buffers: true,
		Records: []tmux.RecordQuery{
			{Kind: tmux.ObjectKindPane, Fields: []string{"pane_id", "pane_title"}},
		},
		Options: []tmux.OptionReadRequest{
			{Session: sess, Name: "@s_opt"},
			{Window: win, Name: "@w_opt"},
			{Pane: pane, Name: "@p_opt"},
		},
		OptionLists: []tmux.OptionListRequest{
			{Session: sess},
			{Window: win},
			{Pane: pane},
		},
		Environments: []tmux.EnvironmentReadRequest{
			{Scope: tmux.ScopeGlobalSession},
			{Session: sess},
		},
	})
	if err != nil {
		t.Fatalf("expanded Server.Read: %v", err)
	}

	if !slices.ContainsFunc(res.Buffers, func(b tmux.BufferInfo) bool {
		return b.Name == "batch-io" && b.Size == len("buffer-payload")
	}) {
		t.Fatalf("Buffers missing batch-io: %+v", res.Buffers)
	}

	if len(res.Records) != 1 || len(res.Records[0].Rows) != 1 ||
		res.Records[0].Rows[0]["pane_title"] != "batch-title" {
		t.Fatalf("Records = %+v, want pane_title=batch-title", res.Records)
	}

	if len(res.Options) != 3 {
		t.Fatalf("Options len = %d, want 3", len(res.Options))
	}

	for i, want := range []string{"sess-val", "win-val", "pane-val"} {
		if got, ok := res.Options[i].Local.Get(); !ok || got != want {
			t.Fatalf("Options[%d].Local = (%q, %v), want (%q, true)", i, got, ok, want)
		}
	}

	if len(res.OptionLists) != 3 ||
		!slices.ContainsFunc(
			res.OptionLists[0],
			func(e tmux.OptionEntry) bool { return e.Name == "@s_opt" },
		) ||
		!slices.ContainsFunc(
			res.OptionLists[1],
			func(e tmux.OptionEntry) bool { return e.Name == "@w_opt" },
		) ||
		!slices.ContainsFunc(
			res.OptionLists[2],
			func(e tmux.OptionEntry) bool { return e.Name == "@p_opt" },
		) {
		t.Fatalf("OptionLists missing expected entries: %+v", res.OptionLists)
	}

	if len(res.Environments) != 2 {
		t.Fatalf("Environments len = %d, want 2", len(res.Environments))
	}

	if !slices.ContainsFunc(res.Environments[0], func(e tmux.EnvironmentEntry) bool {
		v, ok := e.Value.Value.Get()

		return e.Name == "BATCH_GLOBAL" && ok && v == multilineEnv
	}) {
		t.Fatalf("global environment missing multiline entry: %+v", res.Environments[0])
	}

	if !slices.ContainsFunc(res.Environments[1], func(e tmux.EnvironmentEntry) bool {
		v, ok := e.Value.Value.Get()

		return e.Name == "BATCH_SESS" && ok && v == "session-env-val"
	}) {
		t.Fatalf("session environment missing BATCH_SESS: %+v", res.Environments[1])
	}

	// CapturePanes with OmitTitle skips pane_title query while keeping pane body intact.
	if err := pane.SendText(ctx, "printf 'CAPTURE_OMIT_TITLE_OK\\n'\n"); err != nil {
		t.Fatal(err)
	}

	var captures []tmux.PaneCapture

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		captures, err = srv.CapturePanes(
			ctx,
			[]tmux.Pane{pane},
			tmux.CaptureOptions{OmitTitle: true},
		)
		if err != nil || len(captures) != 1 || captures[0].Err != nil {
			t.Fatalf("CapturePanes(OmitTitle) = %+v, %v", captures, err)
		}

		if bytes.Contains(captures[0].Output, []byte("CAPTURE_OMIT_TITLE_OK")) {
			break
		}

		time.Sleep(25 * time.Millisecond)
	}

	if !bytes.Contains(captures[0].Output, []byte("CAPTURE_OMIT_TITLE_OK")) {
		t.Fatalf(
			"CapturePanes(OmitTitle) Output = %q, want CAPTURE_OMIT_TITLE_OK",
			captures[0].Output,
		)
	}

	if captures[0].Title != "" {
		t.Fatalf("CapturePanes(OmitTitle) Title = %q, want empty", captures[0].Title)
	}

	// GuardPane rejects mutations after the pane is replaced/killed.
	split, err := pane.Split(ctx, tmux.SplitOptions{})
	if err != nil {
		t.Fatal(err)
	}

	splitInfo, err := split.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := split.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	err = srv.Batch().
		GuardPane(splitInfo).
		SetGlobalSessionUserOption("@after_dead_pane", "should-not-set").
		Run(ctx)
	if !errors.Is(err, tmux.ErrPaneChanged) {
		t.Fatalf("GuardPane on killed pane err = %v, want ErrPaneChanged", err)
	}

	checkOpt, err := srv.GlobalSessionOptions().User(ctx, "@after_dead_pane")
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := checkOpt.Local.Get(); ok {
		t.Fatalf("guarded mutation ran after GuardPane failed")
	}

	// ManagedControl stays connected across session exit by reattaching to another live session.
	sess2, err := srv.NewSession(ctx, tmux.NewSessionOptions{Name: "backup"})
	if err != nil {
		t.Fatal(err)
	}

	mc, err := srv.ManagedControl(tmux.ManagedControlOptions{PreferredSession: sess.ID()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mc.Close() }()

	conn1, err := mc.Connection(ctx)
	if err != nil {
		t.Fatalf("ManagedControl.Connection: %v", err)
	}

	ci1, ok := conn1.ClientInfo()
	if !ok || !ci1.Name.Valid() {
		t.Fatalf("Connection.ClientInfo() = (%+v, %v), want valid client from handshake", ci1, ok)
	}

	if err := sess.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	// Wait until the first connection observes session exit, then verify ManagedControl reattaches.
	_ = conn1.Wait(ctx)

	read2, err := mc.Read(ctx, tmux.ReadRequest{
		Sessions:             tmux.PresentValue(tmux.QueryOptions{}),
		GlobalSessionOptions: []string{"@after_dead_pane"},
	})
	if err != nil {
		t.Fatalf("ManagedControl.Read with options: %v", err)
	}

	if len(read2.Sessions) != 1 || read2.Sessions[0].ID != sess2.ID() {
		t.Fatalf("ManagedControl.Read sessions = %+v, want [%s]", read2.Sessions, sess2.ID())
	}

	readCtrl, err := mc.Read(ctx, tmux.ReadRequest{
		Sessions: tmux.PresentValue(tmux.QueryOptions{}),
	})
	if err != nil || len(readCtrl.Sessions) != 1 || readCtrl.Sessions[0].ID != sess2.ID() {
		t.Fatalf("ManagedControl control Read after reattach = %+v, %v", readCtrl.Sessions, err)
	}

	conn2, err := mc.Connection(ctx)
	if err != nil {
		t.Fatalf("ManagedControl.Connection after reattach: %v", err)
	}

	if conn2 == conn1 {
		t.Fatalf("ManagedControl did not replace exited control connection")
	}

	if conn2.Server().Transport() != tmux.TransportControl {
		t.Fatalf("reattached transport = %v, want TransportControl", conn2.Server().Transport())
	}

	if ci2, ok := conn2.ClientInfo(); !ok || ci2.PID == ci1.PID {
		t.Fatalf(
			"reattached ClientInfo = (%+v, %v), want distinct live client PID != %d",
			ci2,
			ok,
			ci1.PID,
		)
	}

	// Verify WriteBuffer payload is readable via ReadBuffer.
	bufData, err := srv.ReadBuffer(ctx, buf)
	if err != nil || !bytes.Equal(bufData, []byte("buffer-payload")) {
		t.Fatalf("ReadBuffer = %q, %v; want buffer-payload", bufData, err)
	}
}

func TestIntegrationReviewRegressions(t *testing.T) {
	t.Parallel()

	t.Run(
		"ManagedControl PreferredSession returns ErrNoServer when daemon absent",
		func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			srv, err := tmux.New(tmux.Config{SocketPath: dir + "/missing.sock"})
			if err != nil {
				t.Fatal(err)
			}

			mc, err := srv.ManagedControl(tmux.ManagedControlOptions{
				PreferredSession: tmux.SessionID("$99"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mc.Close() }()

			_, err = mc.Connection(t.Context())
			if !errors.Is(err, tmux.ErrNoServer) {
				t.Fatalf("Connection(missing daemon) err = %v, want ErrNoServer", err)
			}
		},
	)

	t.Run("GuardPane evaluates in observed session for linked windows", func(t *testing.T) {
		t.Parallel()

		srv, sess1, ctx := apiFixture(t)

		sess2, err := srv.NewSession(ctx, tmux.NewSessionOptions{Name: "second"})
		if err != nil {
			t.Fatal(err)
		}

		links1, err := sess1.Windows(ctx)
		if err != nil || len(links1) == 0 {
			t.Fatalf("sess1.Windows: %v", err)
		}

		link2, err := links1[0].Window().Link(ctx, sess2, tmux.LinkOptions{})
		if err != nil {
			t.Fatalf("Window.Link: %v", err)
		}

		panes1, err := sess1.Panes(ctx)
		if err != nil || len(panes1) == 0 {
			t.Fatalf("sess1.Panes: %v", err)
		}

		panes2, err := sess2.Panes(ctx)
		if err != nil || len(panes2) == 0 {
			t.Fatalf("sess2.Panes: %v", err)
		}

		// Both session observations of the linked pane must pass GuardPane.
		if err := srv.Batch().
			GuardPane(panes1[0]).
			SetGlobalSessionUserOption("@linked_ok_1", "yes").
			Run(ctx); err != nil {
			t.Fatalf("GuardPane(sess1) err = %v", err)
		}

		var sess2Pane tmux.PaneInfo

		found := false

		for _, p := range panes2 {
			if sid, ok := p.SessionID.Get(); ok && sid == sess2.ID() &&
				p.WindowID == links1[0].Window().ID() {
				sess2Pane = p
				found = true

				break
			}
		}

		if !found {
			t.Fatalf("did not observe linked pane in sess2 (%+v)", panes2)
		}

		if err := srv.Batch().
			GuardPane(sess2Pane).
			SetGlobalSessionUserOption("@linked_ok_2", "yes").
			Run(ctx); err != nil {
			t.Fatalf("GuardPane(sess2) err = %v", err)
		}

		// Unlinking the window from sess2 must invalidate the sess2 observation even though the pane lives in sess1.
		if err := link2.Unlink(ctx); err != nil {
			t.Fatalf("Unlink: %v", err)
		}

		err = srv.Batch().
			GuardPane(sess2Pane).
			SetGlobalSessionUserOption("@after_unlink", "no").
			Run(ctx)
		if !errors.Is(err, tmux.ErrPaneChanged) {
			t.Fatalf("GuardPane after unlink err = %v, want ErrPaneChanged", err)
		}
	})

	t.Run("unguarded Batch handles large quoted payload", func(t *testing.T) {
		t.Parallel()

		srv, _, ctx := apiFixture(t)
		val := strings.Repeat(`"`, 5000)

		if err := srv.Batch().
			SetGlobalSessionUserOption("@quotes", val).
			Run(ctx); err != nil {
			t.Fatalf("large unguarded Batch.Run: %v", err)
		}

		opt, err := srv.GlobalSessionOptions().User(ctx, "@quotes")
		if err != nil {
			t.Fatal(err)
		}

		if got, ok := opt.Local.Get(); !ok || got != val {
			t.Fatalf("@quotes len = %d (%v), want %d", len(got), ok, len(val))
		}
	})

	t.Run("Read splits many projected RecordQuery entries", func(t *testing.T) {
		t.Parallel()

		srv, _, ctx := apiFixture(t)

		queries := make([]tmux.RecordQuery, 0, 50)
		for range 50 {
			queries = append(queries, tmux.RecordQuery{
				Kind: tmux.ObjectKindPane,
				Fields: []string{
					"pane_id", "window_id", "session_id", "pane_title",
					"pane_current_path", "pane_current_command", "pane_tty",
					"pane_width", "pane_height", "pane_left", "pane_top",
					"pane_active", "history_size", "pane_dead", "cursor_x",
					"cursor_y", "pane_in_mode", "pane_mode",
				},
			})
		}

		res, err := srv.Read(ctx, tmux.ReadRequest{Records: queries})
		if err != nil {
			t.Fatalf("Server.Read many RecordQuery: %v", err)
		}

		if len(res.Records) != len(queries) {
			t.Fatalf("Records len = %d, want %d", len(res.Records), len(queries))
		}

		for i, set := range res.Records {
			if len(set.Rows) != 1 || set.Rows[0]["pane_id"] == "" {
				t.Fatalf("Records[%d] = %+v, want 1 row with pane_id", i, set.Rows)
			}
		}
	})

	t.Run("CapturePanes returns context error when already canceled", func(t *testing.T) {
		t.Parallel()

		srv, sess, ctx := apiFixture(t)

		panes, err := sess.Panes(ctx)
		if err != nil || len(panes) == 0 {
			t.Fatalf("Panes: %v", err)
		}

		canceled, cancel := context.WithCancel(ctx)
		cancel()

		_, err = srv.CapturePanes(canceled, []tmux.Pane{panes[0].Handle()}, tmux.CaptureOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CapturePanes(canceled) err = %v, want context.Canceled", err)
		}
	})
}

func batchUserOptions(count int) ([]string, map[string]string) {
	names := make([]string, count)
	values := make(map[string]string, count)

	for i := range names {
		names[i] = "@batch_chunk_" + strconv.Itoa(i)
		values[names[i]] = strings.Repeat(strconv.Itoa(i%10), 100)
	}

	return names, values
}

func assertServerUserOptions(
	t *testing.T,
	ctx context.Context,
	srv *tmux.Server,
	names []string,
	values map[string]string,
) {
	t.Helper()

	read, err := srv.Read(ctx, tmux.ReadRequest{ServerUserOptions: names})
	if err != nil {
		t.Fatalf("Server.Read: %v", err)
	}

	for _, name := range names {
		want, set := values[name]
		got, ok := read.ServerUserOptions[name].Get()

		if ok != set || got != want {
			t.Fatalf("%s = (%q, %v), want (%q, %v)", name, got, ok, want, set)
		}
	}
}

func TestIntegrationBatchSplitsAtClientMessageLimit(t *testing.T) {
	t.Parallel()

	srv, _, ctx := apiFixture(t)
	names, values := batchUserOptions(300)

	batch := srv.Batch()
	for _, name := range names {
		batch.SetServerUserOption(name, values[name])
	}

	if err := batch.Run(ctx); err != nil {
		t.Fatalf("Batch.Run: %v", err)
	}

	assertServerUserOptions(t, ctx, srv, names, values)
}

func TestIntegrationBatchSplitKeepsWriteBufferInput(t *testing.T) {
	t.Parallel()

	srv, sess, ctx := apiFixture(t)
	names, values := batchUserOptions(300)

	buf, err := tmux.NamedBuffer("batch-chunks")
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("payload\x00with\nbytes")
	batch := srv.Batch().GuardServer(sess.ServerIdentity())

	for i, name := range names {
		if i == len(names)/2 {
			batch.WriteBuffer(buf, payload)
		}

		batch.SetServerUserOption(name, values[name])
	}

	if err := batch.Run(ctx); err != nil {
		t.Fatalf("Batch.Run: %v", err)
	}

	assertServerUserOptions(t, ctx, srv, names, values)

	got, err := srv.ReadBuffer(ctx, buf)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, payload) {
		t.Fatalf("buffer = %q, want %q", got, payload)
	}
}

func TestIntegrationBatchRejectsCommandOverClientMessageLimit(t *testing.T) {
	t.Parallel()

	srv, _, ctx := apiFixture(t)

	err := srv.Batch().
		SetServerUserOption("@batch_small", "set").
		SetServerUserOption("@batch_huge", strings.Repeat("x", 17<<10)).
		Run(ctx)
	if !errors.Is(err, tmux.ErrInputLimit) {
		t.Fatalf("Batch.Run error = %v, want ErrInputLimit", err)
	}

	opErr, ok := errors.AsType[*tmux.OperationError](err)
	if !ok || opErr.Outcome.Effect != tmux.EffectNotSent {
		t.Fatalf("outcome = %+v, want not sent", err)
	}

	assertServerUserOptions(t, ctx, srv, []string{"@batch_small", "@batch_huge"}, nil)
}

func TestIntegrationBatchFailureInLaterCommandListKeepsEarlierEffects(t *testing.T) {
	t.Parallel()

	srv, _, ctx := apiFixture(t)
	names, values := batchUserOptions(300)

	batch := srv.Batch()
	for _, name := range names {
		batch.SetServerUserOption(name, values[name])
	}

	batch.SetGlobalWindowOption(
		"mode-keys",
		tmux.SetOptionOptions{Value: tmux.PresentValue("bogus")},
	)
	batch.SetServerUserOption("@batch_after_failure", "never")

	err := batch.Run(ctx)

	opErr, ok := errors.AsType[*tmux.OperationError](err)
	if !ok {
		t.Fatalf("Batch.Run error = %v, want OperationError", err)
	}

	steps := opErr.Outcome.Steps
	if len(steps) != len(names)+2 {
		t.Fatalf("steps = %d, want %d", len(steps), len(names)+2)
	}

	if steps[0].Effect != tmux.EffectConfirmed {
		t.Fatalf("first step = %v, want confirmed", steps[0].Effect)
	}

	if failed := steps[len(names)].Effect; failed == tmux.EffectConfirmed ||
		failed == tmux.EffectNotSent {
		t.Fatalf("failing step = %v, want rejected or unknown", failed)
	}

	if opErr.Outcome.Effect == tmux.EffectNotSent || opErr.Outcome.Effect == tmux.EffectConfirmed {
		t.Fatalf("aggregate = %v, want a partial outcome", opErr.Outcome.Effect)
	}

	var applied []string

	for i, name := range names {
		if steps[i].Effect == tmux.EffectConfirmed {
			applied = append(applied, name)
		}
	}

	if len(applied) == 0 || len(applied) == len(names) {
		t.Fatalf(
			"confirmed %d of %d options, want an earlier command list only",
			len(applied),
			len(names),
		)
	}

	assertServerUserOptions(t, ctx, srv, applied, values)
	assertServerUserOptions(t, ctx, srv, []string{"@batch_after_failure"}, nil)
}

func TestIntegrationBatchHooks(t *testing.T) {
	t.Parallel()

	srv, session, ctx := apiFixture(t)

	command := testCommand(t, "set-option", "-t", string(session.ID()), "@batch-hook", "fired")

	const hook = "after-rename-window"
	if err := srv.Batch().
		SetHook(session.Hooks(), hook, 0, testSequence(t, command)).
		Run(ctx); err != nil {
		t.Fatalf("Batch.Run SetHook: %v", err)
	}

	assertHook(t, ctx, session, hook, true, command)

	links, err := session.Windows(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := links[0].Window().Rename(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}

	assertUserOption(t, ctx, session, "@batch-hook", "fired")

	if err := srv.Batch().UnsetHook(session.Hooks(), hook, 0).Run(ctx); err != nil {
		t.Fatalf("Batch.Run UnsetHook: %v", err)
	}

	assertHook(t, ctx, session, hook, false, command)

	err = srv.Batch().SetHook(session.Hooks(), hook, -1, testSequence(t, command)).Run(ctx)
	if err == nil {
		t.Fatal("negative hook index was accepted")
	}

	if err := srv.Batch().
		SetHook(srv.GlobalHooks(), "pane-exited", 3, testSequence(t, command)).
		Run(ctx); err != nil {
		t.Fatalf("Batch.Run global SetHook: %v", err)
	}

	hooks, err := srv.GlobalHooks().ListFiltered(ctx, "pane-exited")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(hooks, func(h tmux.HookInfo) bool { return h.Index == 3 }) {
		t.Fatalf("global hook index 3 missing: %+v", hooks)
	}
}
