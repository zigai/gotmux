//go:build integration

package tmuxtest_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
)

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

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := fmt.Sprintf(
		`setsid /bin/sh -c 'echo $$ > %q; exec sleep 60' >/dev/null 2>&1 </dev/null & exec sleep 60`,
		pidFile,
	)

	if _, err := server.NewSession(t.Context(), tmux.NewSessionOptions{
		Name:    "detached",
		Program: tmux.Shell(script),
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
