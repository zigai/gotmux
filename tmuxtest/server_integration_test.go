//go:build integration

package tmuxtest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
)

func TestMain(m *testing.M) {
	if os.Getenv("GOTMUX_TEST_DETACH_CHILD") == "1" {
		pidFile := os.Getenv("GOTMUX_TEST_PIDFILE")
		tmpFile := pidFile + ".tmp"

		if err := os.WriteFile(tmpFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(4)
		}

		if err := os.Rename(tmpFile, pidFile); err != nil {
			os.Exit(5)
		}

		time.Sleep(60 * time.Second)
		os.Exit(0)
	}

	if os.Getenv("GOTMUX_TEST_DETACH_SPAWN") == "1" {
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}

		cmd := exec.CommandContext(context.Background(), exe)

		cmd.Env = append(os.Environ(), "GOTMUX_TEST_DETACH_CHILD=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

		if err := cmd.Start(); err != nil {
			os.Exit(3)
		}

		time.Sleep(60 * time.Second)
		os.Exit(0)
	}

	os.Exit(m.Run())
}

func TestLongNameAndCleanup(t *testing.T) {
	longRoot := filepath.Join(t.TempDir(), strings.Repeat("long-temp-root-", 10))
	if err := os.Mkdir(longRoot, 0o750); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TMPDIR", longRoot)

	var socket string

	t.Run(strings.Repeat("long-fixture-name-", 10), func(t *testing.T) {
		server := tmuxtest.NewServer(t)

		socket = server.Endpoint().SocketPath
		if !filepath.IsAbs(socket) || len(socket) >= 100 {
			t.Fatalf("fixture socket is not short and absolute: %s", socket)
		}

		if _, err := server.Probe(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	if socket == "" {
		return // The subtest already failed or skipped during fixture startup.
	}

	if _, err := os.Stat(filepath.Dir(socket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture directory survived cleanup: %v", err)
	}
}

func TestCleanupKillsReplacementDaemon(t *testing.T) {
	var pid int

	t.Run("restarted-fixture", func(t *testing.T) {
		server := tmuxtest.NewServer(t)
		if err := server.Kill(t.Context()); err != nil {
			t.Fatal(err)
		}

		if _, err := server.NewSession(
			t.Context(),
			tmux.NewSessionOptions{Name: "replacement"},
		); err != nil {
			t.Fatal(err)
		}

		info, err := server.Probe(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		pid = info.Identity.PID
	})

	if pid <= 0 {
		return
	}

	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		t.Fatalf("replacement daemon %d outlived cleanup", pid)
	} else if !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("probe replacement daemon %d: %v", pid, err)
	}
}

func TestCleanupWaitsForPaneProgramsToExit(t *testing.T) {
	var pid int

	t.Run("fixture", func(t *testing.T) {
		server := tmuxtest.NewServer(t)

		session, err := server.NewSession(t.Context(), tmux.NewSessionOptions{
			Name: "slow-exit",
			Program: tmux.Exec(
				"/bin/sh",
				"-c",
				`trap 'sleep 0.5; exit 0' HUP; while :; do sleep 0.05; done`,
			),
		})
		if err != nil {
			t.Fatal(err)
		}

		panes, err := session.Panes(t.Context())
		if err != nil || len(panes) != 1 {
			t.Fatalf("panes = %v, %v", panes, err)
		}

		pid = panes[0].PID
	})

	if pid == 0 {
		return
	}

	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("pane process %d outlived fixture cleanup: %v", pid, err)
	}
}

func TestCleanupSkipsDeadPanes(t *testing.T) {
	server := tmuxtest.NewServer(t)

	session, err := server.NewSession(t.Context(), tmux.NewSessionOptions{
		Name:    "dead",
		Program: tmux.Exec("/bin/sh", "-c", "sleep 0.3"),
	})
	if err != nil {
		t.Fatal(err)
	}

	panes, err := session.Panes(t.Context())
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes = %v, %v", panes, err)
	}

	if err := panes[0].Handle().Options().Set(t.Context(), "remain-on-exit", "on"); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		panes, err = session.Panes(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		if len(panes) == 1 && panes[0].Dead {
			return
		}

		if time.Now().After(deadline) {
			t.Fatal("pane did not die")
		}
	}
}

func TestCleanupHandlesServerWithoutSessions(t *testing.T) {
	server := tmuxtest.NewServer(t)

	if err := server.Options().Set(t.Context(), "exit-empty", "off"); err != nil {
		t.Fatal(err)
	}

	sessions, err := server.Sessions(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, session := range sessions {
		if err := session.Handle().Kill(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// cleanupRecorder runs fixture cleanup on demand and records the errors it reports, so a test
// can drive cleanup through failure paths without failing itself.
type cleanupRecorder struct {
	testing.TB

	cleanups []func()
	errors   []string
}

func newCleanupRecorder(t *testing.T) *cleanupRecorder {
	t.Helper()

	recorder := &cleanupRecorder{TB: t, cleanups: nil, errors: nil}
	t.Cleanup(recorder.runCleanups)

	return recorder
}

func (r *cleanupRecorder) Cleanup(cleanup func()) {
	r.cleanups = append(r.cleanups, cleanup)
}

func (r *cleanupRecorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *cleanupRecorder) runCleanups() {
	for len(r.cleanups) > 0 {
		last := len(r.cleanups) - 1
		cleanup := r.cleanups[last]
		r.cleanups = r.cleanups[:last]

		cleanup()
	}
}

func (r *cleanupRecorder) requireError(t *testing.T, substring string) {
	t.Helper()

	for _, message := range r.errors {
		if strings.Contains(message, substring) {
			return
		}
	}

	t.Fatalf("cleanup errors %q do not mention %q", r.errors, substring)
}

func fixturePIDs(t *testing.T, server *tmux.Server) (int, int) {
	t.Helper()

	info, err := server.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	panes, err := server.Panes(t.Context())
	if err != nil || len(panes) == 0 {
		t.Fatalf("panes = %v, %v", panes, err)
	}

	return info.Identity.PID, panes[len(panes)-1].PID
}

func requireGone(t *testing.T, pid int) {
	t.Helper()

	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}

		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d outlived fixture cleanup: %v", pid, err)
		}
	}
}

func requireRemoved(t *testing.T, server *tmux.Server) {
	t.Helper()

	dir := filepath.Dir(server.Endpoint().SocketPath)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture directory %s survived cleanup: %v", dir, err)
	}
}

func TestCleanupKillsPaneIgnoringHangup(t *testing.T) {
	recorder := newCleanupRecorder(t)
	server := tmuxtest.NewServer(recorder)

	if _, err := server.NewSession(t.Context(), tmux.NewSessionOptions{
		Name: "stubborn",
		Program: tmux.Exec(
			"/bin/sh",
			"-c",
			`trap '' HUP TERM; while :; do sleep 0.05; done`,
		),
	}); err != nil {
		t.Fatal(err)
	}

	daemon, pane := fixturePIDs(t, server)

	recorder.runCleanups()

	recorder.requireError(t, fmt.Sprintf("pane process %d outlived cleanup", pane))
	requireGone(t, daemon)
	requireGone(t, pane)

	if err := syscall.Kill(-pane, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("pane process group %d outlived fixture cleanup: %v", pane, err)
	}

	requireRemoved(t, server)
}

func TestCleanupKillsDaemonUnreachableAtSocket(t *testing.T) {
	recorder := newCleanupRecorder(t)
	server := tmuxtest.NewServer(recorder)
	daemon, pane := fixturePIDs(t, server)

	socket := server.Endpoint().SocketPath
	if err := os.Rename(socket, socket+".moved"); err != nil {
		t.Fatal(err)
	}

	recorder.runCleanups()

	recorder.requireError(t, "killed leaked processes")
	requireGone(t, daemon)
	requireGone(t, pane)
	requireRemoved(t, server)
}

func TestCleanupKillsUnresponsiveDaemon(t *testing.T) {
	recorder := newCleanupRecorder(t)
	server := tmuxtest.NewServer(recorder)
	daemon, pane := fixturePIDs(t, server)

	if err := syscall.Kill(daemon, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	recorder.runCleanups()

	recorder.requireError(t, "could not verify daemon")
	recorder.requireError(t, "killed leaked processes")
	requireGone(t, daemon)
	requireGone(t, pane)
	requireRemoved(t, server)
}

func TestCleanupKillsDetachedPaneGrandchild(t *testing.T) {
	recorder := newCleanupRecorder(t)
	server := tmuxtest.NewServer(recorder)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	if _, err := server.NewSession(t.Context(), tmux.NewSessionOptions{
		Name:    "detached",
		Program: tmux.Exec(exe),
		Env: map[string]string{
			"GOTMUX_TEST_DETACH_SPAWN": "1",
			"GOTMUX_TEST_PIDFILE":      pidFile,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var grandchild int

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			if pid, parseErr := strconv.Atoi(
				strings.TrimSpace(string(data)),
			); parseErr == nil &&
				pid > 0 {
				grandchild = pid

				break
			}
		}

		if time.Now().After(deadline) {
			t.Fatal("detached grandchild did not record its PID")
		}
	}

	t.Cleanup(func() {
		_ = syscall.Kill(grandchild, syscall.SIGKILL)
	})

	recorder.runCleanups()

	recorder.requireError(t, "killed leaked processes")
	requireGone(t, grandchild)
	requireRemoved(t, server)
}
