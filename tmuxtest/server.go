// Package tmuxtest provides private, real-tmux fixtures for library consumers.
// Each fixture owns one short absolute socket path and an explicit empty config.
// The core package never imports this package.
package tmuxtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/gotmux/internal/sweep"
	"github.com/zigai/gotmux/tmux"
)

const (
	cleanupTimeout   = 5 * time.Second
	graceWaitTimeout = 500 * time.Millisecond
	forceTimeout     = 2 * time.Second
	exitPollInterval = 10 * time.Millisecond
	startupTimeout   = 10 * time.Second
	defaultWidth     = 100
	defaultHeight    = 30
)

// NewServer starts an isolated, real tmux daemon fixture with an initial session named "fixture".
//
// Test isolation & environment:
// Uses a dedicated temporary directory with a short absolute path (avoiding UNIX domain socket
// path length limits, typically 104-108 bytes). Creates an empty tmux.conf to prevent loading
// user configuration, and sanitizes HOME, SHELL, TERM, and LC_ALL.
//
// Cleanup ordering (LIFO):
// Server cleanup is registered immediately via [testing.TB.Cleanup]. If the test creates any
// control connections, their cleanup MUST be registered AFTER calling NewServer so that testing's
// LIFO cleanup order gracefully closes control clients before killing the underlying daemon.
//
// Environment variables:
//   - TMUX_TEST_BINARY: path or name of the tmux executable to test (defaults to "tmux").
//   - TMUX_INTEGRATION_REQUIRED: if "1", missing tmux executable fails the test instead of skipping.
//
// Startup, compatibility, and cleanup failures are always treated as hard failures, never skipped.
// When graceful cleanup fails, the fixture's daemons and pane programs are killed with SIGKILL and
// the fixture directory is still removed.
func NewServer(tb testing.TB) *tmux.Server {
	tb.Helper()

	binary := os.Getenv("TMUX_TEST_BINARY")
	if binary == "" {
		binary = "tmux"
	}

	binary, err := exec.LookPath(binary)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) && os.Getenv("TMUX_INTEGRATION_REQUIRED") != "1" {
			tb.Skip("tmux executable missing; set TMUX_INTEGRATION_REQUIRED=1 in integration CI")
		}

		tb.Fatalf("tmux fixture executable: %v", err)
	}

	dir := fixtureDirectory(tb)

	var server *tmux.Server

	tb.Cleanup(func() {
		cleanupDaemon(tb, server, dir)

		if err := os.RemoveAll(dir); err != nil {
			tb.Errorf("remove fixture directory %s: %v", dir, err)
		}
	})

	config := filepath.Join(dir, "tmux.conf")
	if err = os.WriteFile(config, nil, 0o600); err != nil {
		tb.Fatal(err)
	}

	locale := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		locale = "en_US.UTF-8"
	}

	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"SHELL=/bin/sh",
		"TERM=xterm-256color",
		"LC_ALL=" + locale,
	}

	server, err = tmux.New(tmux.Config{
		Binary:     binary,
		SocketPath: filepath.Join(dir, "s"),
		ConfigFile: config,
		Env:        env,
		Dir:        dir,
	})
	if err != nil {
		tb.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()

	session, err := server.NewSession(ctx, tmux.NewSessionOptions{
		Name:    "fixture",
		Program: tmux.Exec("/bin/sh"),
		Size:    tmux.Size{Width: defaultWidth, Height: defaultHeight},
	})
	if err != nil {
		tb.Fatalf("start isolated tmux at %s: %v", dir, err)
	}

	if !session.Valid() {
		tb.Fatal("startup returned a handle without provenance")
	}

	return server
}

func cleanupDaemon(tb testing.TB, server *tmux.Server, dir string) {
	tb.Helper()

	if server == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	panes, stopped := stopDaemons(ctx, tb, server, dir)
	groups := paneGroups(panes)

	if stopped {
		// Pane programs outlive the server for a moment and may still write into HOME, which is
		// the fixture directory, such as bash saving its history on SIGHUP.
		allPanesExited := waitForPanePrograms(ctx, tb, panes, dir)

		// A test may have stopped its own or a replacement daemon right before cleanup;
		// allow already-exiting processes to finish before force-killing leftovers.
		graceCtx, graceCancel := context.WithTimeout(ctx, graceWaitTimeout)
		clearDir := sweep.Wait(graceCtx, dir)

		graceCancel()

		if allPanesExited && clearDir {
			return
		}
	}

	forceKill(tb, dir, groups)
}

func stopDaemons(
	ctx context.Context,
	tb testing.TB,
	server *tmux.Server,
	dir string,
) ([]tmux.PaneInfo, bool) {
	tb.Helper()

	var panes []tmux.PaneInfo

	for {
		info, err := server.Probe(ctx)
		if errors.Is(err, tmux.ErrNoServer) {
			return panes, true
		}

		if err != nil {
			tb.Errorf("fixture cleanup could not verify daemon at %s: %v", dir, err)

			return panes, false
		}

		live, err := livePanes(ctx, server)
		if err != nil && !errors.Is(err, tmux.ErrNoServer) &&
			!errors.Is(err, tmux.ErrServerChanged) {
			tb.Errorf("fixture cleanup could not list panes at %s: %v", dir, err)
		}

		panes = append(panes, live...)

		err = server.KillMatching(ctx, info.Identity)
		if errors.Is(err, tmux.ErrServerChanged) || errors.Is(err, tmux.ErrNoServer) {
			continue
		}

		if err != nil {
			tb.Errorf("fixture cleanup failed at %s: %v", dir, err)

			return panes, false
		}

		if err := waitForExit(ctx, info.Identity.PID); err != nil {
			tb.Errorf("fixture daemon outlived cleanup at %s: %v", dir, err)

			return panes, false
		}
	}
}

func forceKill(tb testing.TB, dir string, groups []int) {
	tb.Helper()

	killed, err := sweep.Kill(dir, groups, forceTimeout)
	if len(killed) > 0 {
		tb.Errorf("fixture cleanup killed leaked processes %v at %s", killed, dir)
	}

	if err != nil {
		tb.Errorf("fixture cleanup could not kill leaked processes at %s: %v", dir, err)
	}
}

func livePanes(ctx context.Context, server *tmux.Server) ([]tmux.PaneInfo, error) {
	sessions, err := server.Sessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}

	if len(sessions) == 0 {
		return nil, nil
	}

	panes, err := server.Panes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list panes: %w", err)
	}

	return panes, nil
}

func waitForPanePrograms(
	ctx context.Context,
	tb testing.TB,
	panes []tmux.PaneInfo,
	dir string,
) bool {
	tb.Helper()

	allExited := true

	for _, pane := range panes {
		// tmux reports no PID for a dead pane, and kill(0, 0) would probe this process's group.
		if pane.PID <= 0 {
			continue
		}

		if err := waitForExit(ctx, pane.PID); err != nil {
			tb.Errorf("fixture pane process %d outlived cleanup at %s: %v", pane.PID, dir, err)

			allExited = false

			continue
		}

		if err := waitForExit(ctx, -pane.PID); err != nil {
			tb.Errorf(
				"fixture pane process group %d outlived cleanup at %s: %v",
				pane.PID,
				dir,
				err,
			)

			allExited = false
		}
	}

	return allExited
}

func paneGroups(panes []tmux.PaneInfo) []int {
	groups := make([]int, 0, len(panes))

	for _, pane := range panes {
		// tmux starts every pane program as the leader of a new session, so its process group
		// ID equals its PID and also covers the children it started.
		if pane.PID > 0 {
			groups = append(groups, pane.PID)
		}
	}

	return groups
}

func waitForExit(ctx context.Context, pid int) error {
	ticker := time.NewTicker(exitPollInterval)
	defer ticker.Stop()

	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for process exit: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func fixtureDirectory(tb testing.TB) string {
	tb.Helper()
	// A caller's TMPDIR and test name can exceed the Unix socket path limit.
	// Unix sockets require a short path independent of TMPDIR; Cleanup removes it; tested on the Go 1.26 baseline.
	//nolint:usetesting // See evidence above.
	dir, err := os.MkdirTemp("/tmp", "tg-")
	if err != nil {
		tb.Fatal(err)
	}

	return dir
}
