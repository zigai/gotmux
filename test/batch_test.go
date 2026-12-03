//go:build integration

package test

import (
	"errors"
	"testing"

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
