//go:build integration

package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
)

func TestIntegrationControlParityAndExplicitSubprocess(t *testing.T) {
	s := tmuxtest.NewServer(t)
	ctx := integrationContext(t)

	session, e := s.FindSession(ctx, "fixture")
	if e != nil {
		t.Fatal(e)
	}

	conn := apiControl(t, ctx, s, session)

	stream, e := conn.Events(ctx, tmux.EventOptions{})
	if e != nil {
		t.Fatal(e)
	}

	t.Cleanup(func() { _ = stream.Close() })

	plain, controlled := transportPanes(t, ctx, s, conn)

	pane := controlled.Handle()
	if _, e = pane.Capture(
		ctx,
		tmux.CaptureOptions{},
	); !errors.Is(
		e,
		tmux.ErrTransportUnsupported,
	) {
		t.Fatalf("unsafe control capture accepted: %v", e)
	}

	aux, e := pane.ViaSubprocess()
	if e != nil {
		t.Fatal(e)
	}

	assertSameCapture(t, ctx, aux, plain.Handle())

	if e = pane.SetTitle(ctx, "control-literal-#{id}"); e != nil {
		t.Fatal(e)
	}

	data, e := pane.Format(ctx, tmux.Format("%%end 1 1 1\n#{pane_title}"))
	if e != nil || string(data) != "%end 1 1 1\ncontrol-literal-#{id}" {
		t.Fatalf("delimiter framing: %q %v", data, e)
	}

	if e = conn.Close(); e != nil {
		t.Fatal(e)
	}

	if _, e = aux.Info(ctx); !errors.Is(e, tmux.ErrClosed) {
		t.Fatalf("subprocess handle outlived connection: %v", e)
	}
}

func transportPanes(
	t *testing.T,
	ctx context.Context,
	s *tmux.Server,
	conn *tmux.Connection,
) (tmux.PaneInfo, tmux.PaneInfo) {
	t.Helper()

	plain, e := s.Panes(ctx)
	if e != nil {
		t.Fatal(e)
	}

	controlled, e := conn.Server().Panes(ctx)
	if e != nil {
		t.Fatal(e)
	}

	if len(plain) != len(controlled) || plain[0].ID != controlled[0].ID ||
		plain[0].Title != controlled[0].Title {
		t.Fatal("transport record mismatch")
	}

	return plain[0], controlled[0]
}

func assertSameCapture(t *testing.T, ctx context.Context, a tmux.Pane, b tmux.Pane) {
	t.Helper()

	first, e := a.Capture(ctx, tmux.CaptureOptions{})
	if e != nil {
		t.Fatal(e)
	}

	second, e := b.Capture(ctx, tmux.CaptureOptions{})
	if e != nil || !bytes.Equal(first, second) {
		t.Fatal("subprocess capture mismatch", e)
	}
}

func TestIntegrationOpenControlMissingSessionIsNotFound(t *testing.T) {
	server, _, ctx := apiFixture(t)

	if _, err := server.OpenControl(
		ctx,
		"$999",
		tmux.ControlOptions{},
	); !errors.Is(
		err,
		tmux.ErrNotFound,
	) {
		t.Fatalf("missing session: %v, want ErrNotFound", err)
	}

	if clients, err := server.Clients(ctx); err != nil || len(clients) != 0 {
		t.Fatalf("clients after failed open = %d %v, want none", len(clients), err)
	}
}

func TestIntegrationOpenControlBindsAnsweringDaemon(t *testing.T) {
	server, session, ctx := apiFixture(t)
	conn := apiControl(t, ctx, server, session)

	probe, err := server.Probe(ctx)
	if err != nil {
		t.Fatal(err)
	}

	sessions, err := conn.Server().Sessions(ctx)
	if err != nil || len(sessions) == 0 {
		t.Fatal("control sessions", err)
	}

	bound := sessions[0].Handle().ServerIdentity()
	if bound.PID != probe.Identity.PID || !bound.Started.Equal(probe.Identity.Started) ||
		bound.ReportedSocket != probe.Identity.ReportedSocket ||
		bound.Generation == 0 {
		t.Fatalf("control-bound identity = %+v, daemon = %+v", bound, probe.Identity)
	}

	version, err := conn.Server().Version(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if version.Major != probe.Version.Major || version.Minor != probe.Version.Minor {
		t.Fatalf("control version = %+v, daemon reports %+v", version, probe.Version)
	}

	if _, err := conn.SubprocessServer().
		OpenControl(ctx, session.ID(), tmux.ControlOptions{}); !errors.Is(
		err,
		tmux.ErrTransportUnsupported,
	) {
		t.Fatalf("open from bound server: %v, want ErrTransportUnsupported", err)
	}
}

func TestIntegrationReadOnlyControlRejectsRequestsPromptly(t *testing.T) {
	server, session, ctx := apiFixture(t)
	readOnly := tmux.ControlOptions{Flags: []tmux.ClientFlag{tmux.ClientFlagReadOnly}}

	conn, err := server.OpenControl(ctx, session.ID(), readOnly)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	client, err := conn.Client(requestCtx)
	if err != nil {
		t.Fatalf("read-only connection client: %v", err)
	}

	info, err := client.Info(requestCtx)
	if err != nil || !info.ReadOnly {
		t.Fatalf("read-only connection client info = %+v %v", info, err)
	}

	_, err = conn.Server().Clients(requestCtx)
	if err != nil && !errors.Is(err, tmux.ErrTransportUnsupported) {
		t.Fatalf("read-only control query = %v, want a result or ErrTransportUnsupported", err)
	}

	bound, err := conn.SubprocessServer().FindSession(requestCtx, "fixture")
	if err != nil {
		t.Fatal(err)
	}

	if err := bound.Rename(requestCtx, "renamed"); err != nil {
		t.Fatalf("subprocess rename beside read-only control: %v", err)
	}

	created, _, err := server.OpenControlNewSession(
		requestCtx,
		tmux.ControlNewSessionOptions{Name: "read-only-created", Control: readOnly},
	)
	if err != nil {
		t.Fatalf("read-only control new session: %v", err)
	}

	_ = created.Close()
}

// TestIntegrationSubprocessServerNeverAutoSpawns verifies that a connection's subprocess servers
// strictly forbid auto-spawning replacement daemons across all execution paths.
func TestIntegrationSubprocessServerNeverAutoSpawns(t *testing.T) {
	server, session, ctx := apiFixture(t)

	connection, err := server.OpenControl(
		ctx,
		session.ID(),
		tmux.ControlOptions{PaneOutput: false, QueuedBytes: 0},
	)
	if err != nil {
		t.Fatal(err)
	}

	subprocess := connection.SubprocessServer()

	pingCmd, err := tmux.NewCommand("display-message", "-p", "alive")
	if err != nil {
		t.Fatal(err)
	}

	res, err := subprocess.RunWith(ctx, pingCmd, tmux.RunOptions{Start: tmux.StartPolicyAllowStart})
	if err != nil {
		t.Fatalf("subprocess RunWith while alive failed: %v", err)
	}

	if !bytes.Contains(res.Stdout, []byte("alive")) {
		t.Fatalf("expected 'alive', got %q", string(res.Stdout))
	}

	_ = server.Kill(ctx)
	_ = connection.Close()

	leakCmd, err := tmux.NewCommand("new-session", "-d", "-s", "leak-attempt")
	if err != nil {
		t.Fatal(err)
	}

	_, err = subprocess.Run(ctx, leakCmd)
	if err == nil {
		t.Fatal("expected subprocess.Run to fail after daemon killed")
	}

	_, err = subprocess.RunWith(ctx, leakCmd, tmux.RunOptions{Start: tmux.StartPolicyAllowStart})
	if err == nil {
		t.Fatal("expected subprocess.RunWith to fail after daemon killed")
	}

	_, err = server.Panes(ctx)
	if !errors.Is(err, tmux.ErrNoServer) {
		t.Fatalf("expected ErrNoServer, indicating no daemon was spawned, got %v", err)
	}
}

// TestIntegrationControlExitLifecycle verifies that when the target session is terminated,
// the control connection receives %exit, transitions to closed, and conn.Wait unblocks cleanly.
func TestIntegrationControlExitLifecycle(t *testing.T) {
	server, session, ctx := apiFixture(t)

	conn, err := server.OpenControl(ctx, session.ID(), tmux.ControlOptions{
		PaneOutput: false,
	})
	if err != nil {
		t.Fatalf("OpenControl failed: %v", err)
	}

	closeOnCleanup(t, conn)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- conn.Wait(ctx)
	}()

	if err := session.Kill(ctx); err != nil {
		t.Fatalf("session.Kill failed: %v", err)
	}

	select {
	case err := <-waitDone:
		if err != nil && !errors.Is(err, tmux.ErrClosed) {
			t.Fatalf("conn.Wait exited with unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("conn.Wait did not unblock within 5 seconds of session termination")
	}
}

func TestIntegrationKilledControlClientReportsItsExit(t *testing.T) {
	server, session, ctx := apiFixture(t)

	conn, err := server.OpenControl(ctx, session.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatal(err)
	}

	client, err := conn.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}

	info, err := client.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Kill(info.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	err = conn.Wait(ctx)
	if _, ok := errors.AsType[*exec.ExitError](err); !ok || !errors.Is(err, tmux.ErrClosed) {
		t.Fatalf("killed client wait = %v, want ErrClosed with its exit status", err)
	}
}

func TestIntegrationEventStreamDeliversExitBeforeClose(t *testing.T) {
	server, session, ctx := apiFixture(t)

	conn, err := server.OpenControl(ctx, session.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatal(err)
	}

	closeOnCleanup(t, conn)

	stream, err := conn.Events(ctx, tmux.EventOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()

	if err := session.Kill(ctx); err != nil {
		t.Fatal(err)
	}

	var names []string

	for {
		event, err := stream.Next(ctx)
		if err != nil {
			if !errors.Is(err, tmux.ErrClosed) {
				t.Fatalf("terminal error = %v, want ErrClosed", err)
			}

			break
		}

		names = append(names, event.RawName())
	}

	if len(names) == 0 || names[len(names)-1] != "exit" {
		t.Fatalf("events before close = %q, want them to end with exit", names)
	}
}

func TestIntegrationOpenControlIgnoresAmbientTMUXWithEmptyTTYPane(t *testing.T) {
	server, session, ctx := apiFixture(t)

	splitCmd, err := tmux.NewCommand("split-window", "-d", "-t", string(session.ID()), "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := server.Run(ctx, splitCmd); err != nil {
		t.Fatalf("create empty-tty pane: %v", err)
	}

	info, err := server.Info(ctx)
	if err != nil {
		t.Fatalf("query server info: %v", err)
	}

	var env []string

	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "TMUX" || key == "TMUX_PANE" {
			continue
		}

		env = append(env, entry)
	}

	env = append(
		env,
		fmt.Sprintf(
			"TMUX=%s,%d,%s",
			server.Endpoint().String(),
			info.Identity.PID,
			strings.TrimPrefix(string(session.ID()), "$"),
		),
		"TMUX_PANE=%0",
	)

	nested, err := tmux.New(tmux.Config{
		SocketPath: server.Endpoint().String(),
		ConfigFile: "/dev/null",
		Env:        env,
	})
	if err != nil {
		t.Fatalf("create nested server handle: %v", err)
	}

	conn, err := nested.OpenControl(ctx, session.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatalf("OpenControl with ambient TMUX and empty-tty pane failed: %v", err)
	}

	closeOnCleanup(t, conn)

	created, createdSession, err := nested.OpenControlNewSession(
		ctx,
		tmux.ControlNewSessionOptions{Name: "nested-control"},
	)
	if err != nil {
		t.Fatalf("OpenControlNewSession with ambient TMUX and empty-tty pane failed: %v", err)
	}

	closeOnCleanup(t, created)
	t.Cleanup(func() { _ = createdSession.Kill(context.Background()) })
}

func TestIntegrationOpenControlStartupErrorIncludesStderr(t *testing.T) {
	server, _, ctx := apiFixture(t)

	_, err := server.OpenControl(ctx, "$999", tmux.ControlOptions{})
	if !errors.Is(err, tmux.ErrNotFound) {
		t.Fatalf("missing session error = %v, want ErrNotFound", err)
	}

	cmdErr, ok := errors.AsType[*tmux.CommandError](err)
	if !ok {
		t.Fatalf("missing session error = %T (%v), want *tmux.CommandError", err, err)
	}

	if cmdErr.Command != "attach-session" {
		t.Fatalf("CommandError.Command = %q, want attach-session", cmdErr.Command)
	}

	if !strings.Contains(string(cmdErr.Result.Stderr), "can't find session") {
		t.Fatalf(
			"CommandError.Result.Stderr = %q, want session-not-found text",
			cmdErr.Result.Stderr,
		)
	}

	if strings.Count(err.Error(), "tmux: closed") > 1 {
		t.Fatalf("error repeated tmux: closed: %v", err)
	}
}
