//go:build integration

package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zigai/gotmux/internal/sweep"
	"github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
)

const observationInterval = 5 * time.Millisecond

// injectionMarker is per process so concurrent runs cannot interfere.
var injectionMarker = filepath.Join(os.TempDir(), fmt.Sprintf("gotmux-injection-%d", os.Getpid()))

// closeOnCleanup ignores a resource the test already closed.
func closeOnCleanup(tb testing.TB, c io.Closer) {
	tb.Helper()
	tb.Cleanup(func() {
		if err := c.Close(); err != nil && !errors.Is(err, os.ErrClosed) &&
			!errors.Is(err, tmux.ErrClosed) {
			tb.Errorf("close: %v", err)
		}
	})
}

func integrationContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func apiFixture(t *testing.T) (*tmux.Server, tmux.Session, context.Context) {
	t.Helper()

	server := tmuxtest.NewServer(t)
	ctx := integrationContext(t)

	session, err := server.FindSession(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}

	return server, session, ctx
}

func literalDirectory(t *testing.T) string {
	t.Helper()

	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"#data", "##data"} {
		if err := os.Mkdir(filepath.Join(directory, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	return filepath.Join(directory, "##data")
}

func apiControl(
	t *testing.T,
	ctx context.Context,
	server *tmux.Server,
	session tmux.Session,
) *tmux.Connection {
	t.Helper()

	var options tmux.ControlOptions

	connection, err := server.OpenControl(ctx, session.ID(), options)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := connection.Close(); err != nil {
			t.Error(err)
		}
	})

	return connection
}

func firstPane(t *testing.T, ctx context.Context, s *tmux.Server) tmux.Pane {
	t.Helper()

	panes, e := s.Panes(ctx)
	if e != nil || len(panes) == 0 {
		t.Fatalf("panes: %v (%d)", e, len(panes))
	}

	return panes[0].Handle()
}

func awaitObservation(t *testing.T, ctx context.Context, description string, observe func() bool) {
	t.Helper()

	ticker := time.NewTicker(observationInterval)
	defer ticker.Stop()

	for {
		if observe() {
			return
		}

		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

type namedStep struct {
	name string
	run  func() error
}

func runSteps(t *testing.T, steps []namedStep) {
	t.Helper()

	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s failed: %v", step.name, err)
		}
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()

	//nolint:usetesting // Unix domain socket path length limits on Darwin (104 bytes) require short paths in /tmp.
	dir, err := os.MkdirTemp("/tmp", "tg-")
	if err != nil {
		t.Fatal(err)
	}

	// Tests in this package start ad-hoc daemons with sockets here, and their own cleanup can
	// miss one, such as after a startup that failed midway.
	t.Cleanup(func() {
		killed, err := sweep.Kill(dir, nil, 5*time.Second)
		if len(killed) > 0 {
			t.Logf("killed leftover processes %v using %s", killed, dir)
		}

		if err != nil {
			t.Errorf("kill leftover processes using %s: %v", dir, err)
		}

		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove %s: %v", dir, err)
		}
	})

	return dir
}

func testEnvironment(dir string) []string {
	locale := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		locale = "en_US.UTF-8"
	}

	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"SHELL=/bin/sh",
		"TERM=xterm-256color",
		"LC_ALL=" + locale,
	}
}

func fatalCommand(t *testing.T, call string, err error) {
	t.Helper()

	if cmdErr, ok := errors.AsType[*tmux.CommandError](err); ok {
		t.Fatalf(
			"%s failed: %v; stderr: %q, stdout: %q",
			call,
			err,
			cmdErr.Result.Stderr,
			cmdErr.Result.Stdout,
		)
	}

	t.Fatalf("%s failed: %v", call, err)
}

// supportedDaemonVersion accepts numeric 3.7+ and the unversioned OpenBSD form, which
// the library accepts only after the daemon shows a supported feature.
func supportedDaemonVersion(v tmux.Version) bool {
	return v.AtLeast(3, 7) ||
		(v.Major == 0 && v.Minor == 0 && strings.HasPrefix(v.Suffix, "openbsd-"))
}
