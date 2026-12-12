//go:build integration

package test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
)

func TestIntegrationCoordinationWait(t *testing.T) {
	server, _, ctx := apiFixture(t)
	if err := server.WaitFor(
		context.Background(),
		"channel",
	); !errors.Is(
		err,
		tmux.ErrInvalidArgument,
	) {
		t.Fatalf("deadline-free wait: %v", err)
	}
	// tmux retains a signal sent before a waiter, eliminating a timing race.
	if err := server.Notify(ctx, "channel"); err != nil {
		t.Fatal(err)
	}

	if err := server.WaitFor(ctx, "channel"); err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	if err := server.WaitFor(short, "unsignaled"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unsignaled wait: %v", err)
	}
	// Release any server-side waiter left by cancellation, then prove readmission.
	if err := server.Notify(ctx, "unsignaled"); err != nil {
		t.Fatal(err)
	}

	if _, err := server.Panes(ctx); err != nil {
		t.Fatalf("readmission: %v", err)
	}
}

func TestIntegrationCoordinationLock(t *testing.T) {
	server, _, ctx := apiFixture(t)
	if err := server.Lock(context.Background(), "lock"); !errors.Is(err, tmux.ErrInvalidArgument) {
		t.Fatalf("deadline-free lock: %v", err)
	}
	if err := server.Lock(ctx, "lock"); err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	if err := server.Lock(short, "lock"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock acquired: %v", err)
	}
	if err := server.Unlock(ctx, "lock"); err != nil {
		t.Fatal(err)
	}
	// A separate channel avoids inferring retraction of a canceled server waiter.
	if err := server.Lock(ctx, "fresh"); err != nil {
		t.Fatal(err)
	}
	if err := server.Unlock(ctx, "fresh"); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationCoordinationCallerDeadlineBoundsWaits(t *testing.T) {
	server, _, ctx := apiFixture(t)

	const commandTimeout = 200 * time.Millisecond

	release := 3 * commandTimeout

	short, err := tmux.New(tmux.Config{
		Binary:     os.Getenv("TMUX_TEST_BINARY"),
		SocketPath: server.Endpoint().SocketPath,
		SocketName: "",
		ConfigFile: "",
		Env:        nil,
		Dir:        "",
		Limits: tmux.Limits{
			CommandTimeout: commandTimeout,
			OutputBytes:    0,
			InputBytes:     0,
			Concurrent:     0,
		},
		UTF8:             tmux.UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         tmux.LogLevelNone,
		LoginShell:       false,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("WaitFor", func(t *testing.T) {
		signal := time.AfterFunc(release, func() { _ = server.Notify(ctx, "late") })
		defer signal.Stop()

		if err := short.WaitFor(ctx, "late"); err != nil {
			t.Fatalf("wait signaled after CommandTimeout but within the caller deadline: %v", err)
		}
	})

	t.Run("Lock", func(t *testing.T) {
		if err := server.Lock(ctx, "held"); err != nil {
			t.Fatal(err)
		}

		unlock := time.AfterFunc(release, func() { _ = server.Unlock(ctx, "held") })
		defer unlock.Stop()

		if err := short.Lock(ctx, "held"); err != nil {
			t.Fatalf("lock released after CommandTimeout but within the caller deadline: %v", err)
		}

		if err := short.Unlock(ctx, "held"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestIntegrationCoordinationWaitsRefuseControlTransport(t *testing.T) {
	server, session, ctx := apiFixture(t)
	bound := apiControl(t, ctx, server, session).Server()

	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"WaitFor", func() error { return bound.WaitFor(ctx, "control-wait") }},
		{"Lock", func() error { return bound.Lock(ctx, "control-lock") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()

			var op *tmux.OperationError
			if !errors.Is(err, tmux.ErrTransportUnsupported) || !errors.As(err, &op) ||
				op.Outcome.Effect != tmux.EffectNotSent {
				t.Fatalf("got %v, want ErrTransportUnsupported with effect EffectNotSent", err)
			}
		})
	}

	// The lock was never taken: the subprocess transport can acquire it at once.
	if err := server.Lock(ctx, "control-lock"); err != nil {
		t.Fatal(err)
	}
	if err := server.Unlock(ctx, "control-lock"); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationSourceParseOnly(t *testing.T) {
	server, session, ctx := apiFixture(t)
	path := filepath.Join(t.TempDir(), "literal config.conf")

	data := []byte("set-option -t " + string(session.ID()) + " @source-effect applied\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	var options tmux.SourceOptions

	options.ParseOnly = true
	if _, err := server.SourceFile(ctx, path, options); err != nil {
		t.Fatal(err)
	}

	value, err := session.Options().User(ctx, "@source-effect")
	if err != nil || value.Local.State() != tmux.ValueStateUnavailable {
		t.Fatalf("parse-only had effects: %+v, %v", value, err)
	}

	options.ParseOnly = false
	if _, err := server.SourceFile(ctx, path, options); err != nil {
		t.Fatal(err)
	}

	assertUserOption(t, ctx, session, "@source-effect", "applied")

	if err := os.WriteFile(path, []byte("not-a-tmux-command\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	options.ParseOnly = true
	if _, err := server.SourceFile(ctx, path, options); err == nil {
		t.Fatal("invalid source accepted")
	}

	assertUserOption(t, ctx, session, "@source-effect", "applied")
}

func TestIntegrationArrayInterruption(t *testing.T) {
	server, session, ctx := apiFixture(t)

	var create tmux.NewSessionOptions

	create.Name = "survivor"

	survivor, err := server.NewSession(ctx, create)
	if err != nil {
		t.Fatal(err)
	}

	sequence := testSequence(
		t,
		testCommand(t, "set-hook", "-u", "-t", string(session.ID()), "after-set-option[0]"),
		testCommand(t, "set-option", "-t", string(survivor.ID()), "@first-step", "confirmed"),
		testCommand(t, "kill-session", "-t", string(session.ID())),
	)
	if err := session.Hooks().Set(ctx, "after-set-option", 0, sequence); err != nil {
		t.Fatal(err)
	}

	updates := []tmux.ArrayUpdate{
		{Index: 2, Value: "first", Unset: false},
		{Index: 7, Value: "second", Unset: false},
		{Index: 8, Value: "third", Unset: false},
	}

	result, err := session.Options().UpdateArray(ctx, "update-environment", updates)
	if err == nil {
		t.Fatal("batch succeeded after target was removed")
	}

	if len(result.Applied) != 1 || result.Applied[0] != 0 {
		t.Fatalf("confirmed prefix: %+v, %v", result, err)
	}

	failure, ok := errors.AsType[*tmux.OperationError](err)
	if !ok || len(failure.Outcome.Steps) != len(updates) {
		t.Fatalf("missing steps: %v", err)
	}

	steps := failure.Outcome.Steps
	if steps[0].Effect != tmux.EffectConfirmed || steps[1].Effect == tmux.EffectConfirmed ||
		steps[2].Effect != tmux.EffectNotSent {
		t.Fatalf("partial effects: %+v", steps)
	}

	assertUserOption(t, ctx, survivor, "@first-step", "confirmed")

	if _, err := session.Info(ctx); !errors.Is(err, tmux.ErrNotFound) {
		t.Fatalf("target survived hook: %v", err)
	}
}

func TestIntegrationRunShellDelay(t *testing.T) {
	server, _, ctx := apiFixture(t)

	res, err := server.RunShell(ctx, "echo delay_test", tmux.RunShellOptions{
		Delay: 50 * time.Millisecond,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("expected RunShell with Delay 0.05 to succeed, got err=%v, res=%+v", err, res)
	}

	_, err = server.RunShell(ctx, "echo delay_negative", tmux.RunShellOptions{
		Delay: -time.Second,
	})
	if !errors.Is(err, tmux.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for negative Delay, got: %v", err)
	}
}

func TestIntegrationSourceTextAndStdin(t *testing.T) {
	server, session, ctx := apiFixture(t)

	config := `%if 1
set-option -t ` + string(session.ID()) + ` @cond_branch "branch_taken"
%else
set-option -t ` + string(session.ID()) + ` @cond_branch "not_taken"
%endif

# Escaped literals and semicolon in string
set-option -t ` + string(session.ID()) + ` @escaped_literal "literal;with#{special}"
`

	res, err := server.SourceText(ctx, config, tmux.SourceOptions{})
	if err != nil {
		t.Fatalf("SourceText failed: %v", err)
	}

	if res.ExitCode != 0 {
		t.Fatalf("unexpected exit code: %d", res.ExitCode)
	}

	assertUserOption(t, ctx, session, "@cond_branch", "branch_taken")
	assertUserOption(t, ctx, session, "@escaped_literal", "literal;with#{special}")

	parseOnlyConfig := `set-option -t ` + string(session.ID()) + ` @parse_only "should_not_be_set"`
	if _, err := server.SourceText(
		ctx,
		parseOnlyConfig,
		tmux.SourceOptions{ParseOnly: true},
	); err != nil {
		t.Fatalf("SourceText with ParseOnly failed: %v", err)
	}

	val, err := session.Options().User(ctx, "@parse_only")
	if err != nil || val.Local.State() != tmux.ValueStateUnavailable {
		t.Fatalf("ParseOnly option was unexpectedly set: %+v, %v", val, err)
	}

	verboseConfig := `set-option -t ` + string(session.ID()) + ` @verbose_opt "is_set"`

	verboseRes, err := server.SourceText(ctx, verboseConfig, tmux.SourceOptions{Verbose: true})
	if err != nil {
		t.Fatalf("SourceText with Verbose failed: %v", err)
	}

	assertUserOption(t, ctx, session, "@verbose_opt", "is_set")

	if len(verboseRes.Stdout) == 0 && len(verboseRes.Stderr) == 0 {
		t.Fatalf(
			"expected verbose output, got stdout=%q stderr=%q",
			verboseRes.Stdout,
			verboseRes.Stderr,
		)
	}

	rawCmd, err := tmux.NewCommand("source-file", "-")
	if err != nil {
		t.Fatalf("NewCommand failed: %v", err)
	}

	rawConfig := []byte(
		"set-option -t " + string(session.ID()) + " @raw_source \"from_raw_runwith\"\n",
	)
	if _, err := server.RunWith(ctx, rawCmd, tmux.RunOptions{Input: rawConfig}); err != nil {
		t.Fatalf("RunWith source-file - failed: %v", err)
	}

	assertUserOption(t, ctx, session, "@raw_source", "from_raw_runwith")
}

func TestIntegrationCoordinationShellAndLock(t *testing.T) {
	server, session, ctx := apiFixture(t)

	shellScript := "sleep 0.05 && echo shell_ran_yes"

	var shellOptions tmux.RunShellOptions

	shellOptions.Delay = 50 * time.Millisecond

	res, err := server.RunShell(ctx, shellScript, shellOptions)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunShell with Delay failed: %v, res: %+v", err, res)
	}

	if !bytes.Contains(res.Stdout, []byte("shell_ran_yes")) {
		t.Fatalf("expected stdout to contain 'shell_ran_yes', got: %q", string(res.Stdout))
	}

	cmdTrue := testCommand(t, "set-option", "-t", string(session.ID()), "@if_shell", "true_branch")

	cmdFalse := testCommand(
		t,
		"set-option",
		"-t",
		string(session.ID()),
		"@if_shell",
		"false_branch",
	)
	if err := server.IfShell(
		ctx,
		"true",
		testSequence(t, cmdTrue),
		testSequence(t, cmdFalse),
	); err != nil {
		t.Fatalf("IfShell true branch failed: %v", err)
	}

	assertUserOption(t, ctx, session, "@if_shell", "true_branch")

	if err := server.IfShell(
		ctx,
		"false",
		testSequence(t, cmdTrue),
		testSequence(t, cmdFalse),
	); err != nil {
		t.Fatalf("IfShell false branch failed: %v", err)
	}

	assertUserOption(t, ctx, session, "@if_shell", "false_branch")

	if err := server.LockScreen(ctx); err != nil {
		t.Fatalf("Server.LockScreen failed: %v", err)
	}
}

func TestIntegrationShellScriptsReachShellLiterally(t *testing.T) {
	server, session, ctx := apiFixture(t)

	res, err := server.RunShell(
		ctx,
		`x=a/b/c; printf '%s %s' "${x##*/}" '#{session_name} %H'`,
		tmux.RunShellOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := string(bytes.TrimSpace(res.Stdout)), "c #{session_name} %H"; got != want {
		t.Fatalf("run-shell stdout = %q, want %q", got, want)
	}

	cmdTrue := testCommand(t, "set-option", "-t", string(session.ID()), "@if_literal", "true")
	cmdFalse := testCommand(t, "set-option", "-t", string(session.ID()), "@if_literal", "false")

	if err := server.IfShell(
		ctx,
		`x=a/b/c; [ "${x##*/}" = c ] && [ '#{session_name}' = '#''{session_name}' ]`,
		testSequence(t, cmdTrue),
		testSequence(t, cmdFalse),
	); err != nil {
		t.Fatal(err)
	}

	assertUserOption(t, ctx, session, "@if_literal", "true")
}

func TestIntegrationRelativeDirResolvesToConfigDir(t *testing.T) {
	ctx := integrationContext(t)
	root := shortTempDir(t)
	daemonDir := filepath.Join(root, "daemon")
	clientDir := filepath.Join(root, "client")
	hashSub := filepath.Join(clientDir, "sub#dir")

	for _, dir := range []string{
		filepath.Join(daemonDir, "sub"),
		filepath.Join(clientDir, "sub"),
		hashSub,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	sock := filepath.Join(root, "s")

	daemonSrv, err := tmux.New(tmux.Config{
		Binary:     os.Getenv("TMUX_TEST_BINARY"),
		SocketPath: sock,
		ConfigFile: "/dev/null",
		Env:        testEnvironment(root),
		Dir:        daemonDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	sess, err := daemonSrv.NewSession(ctx, tmux.NewSessionOptions{Name: "dirs"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = daemonSrv.Kill(context.Background()) })

	clientSrv, err := tmux.New(tmux.Config{
		Binary:     os.Getenv("TMUX_TEST_BINARY"),
		SocketPath: sock,
		ConfigFile: "/dev/null",
		Env:        testEnvironment(root),
		Dir:        clientDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	wantSub, err := filepath.EvalSymlinks(filepath.Join(clientDir, "sub"))
	if err != nil {
		t.Fatal(err)
	}

	wantHash, err := filepath.EvalSymlinks(hashSub)
	if err != nil {
		t.Fatal(err)
	}

	res, err := clientSrv.RunShell(
		ctx,
		"pwd -P",
		tmux.RunShellOptions{Dir: "sub", IncludeStderr: true},
	)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(bytes.TrimSpace(res.Stdout)); got != wantSub {
		t.Fatalf("RunShell(Dir=sub) pwd = %q, want %q", got, wantSub)
	}

	resHash, err := clientSrv.RunShell(
		ctx,
		"pwd -P",
		tmux.RunShellOptions{Dir: "sub#dir", IncludeStderr: true},
	)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(bytes.TrimSpace(resHash.Stdout)); got != wantHash {
		t.Fatalf("RunShell(Dir=sub#dir) pwd = %q, want %q", got, wantHash)
	}

	conn, err := clientSrv.OpenControl(ctx, sess.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctrlSess, err := conn.Server().NewSession(ctx, tmux.NewSessionOptions{
		Name:    "ctrl-dir",
		Dir:     "sub",
		Program: tmux.Exec("/bin/sh"),
	})
	if err != nil {
		t.Fatal(err)
	}

	panes, err := ctrlSess.Panes(ctx)
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes = %v, %v", panes, err)
	}

	gotPanePath := panes[0].CurrentPath
	if resolved, err := filepath.EvalSymlinks(gotPanePath); err == nil {
		gotPanePath = resolved
	}

	if gotPanePath != wantSub {
		t.Fatalf("control NewSession(Dir=sub) path = %q, want %q", gotPanePath, wantSub)
	}
}
