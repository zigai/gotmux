package sweep

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestKillKnownGroupWithoutPS(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found in PATH")
	}

	cmd := exec.CommandContext(t.Context(), sleepPath, "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	reaped := make(chan struct{})

	go func() {
		_ = cmd.Wait()

		close(reaped)
	}()

	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)

		<-reaped
	})

	t.Setenv("PATH", "/nonexistent-xyz")

	if _, err := Kill("/nonexistent-dir-xyz", []int{cmd.Process.Pid}, 2*time.Second); err != nil {
		t.Fatalf("Kill with known group and no ps in PATH: %v", err)
	}

	<-reaped

	if err := syscall.Kill(cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process %d still alive after Kill: %v", cmd.Process.Pid, err)
	}
}

func TestReferencingPSSkipsUnavailableBinary(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		t.Setenv("PATH", "/nonexistent-xyz")

		pids, err := referencingPS(t.Context(), "/tmp/tg-test", "/tmp/tg-test/")
		if err != nil || len(pids) != 0 {
			t.Fatalf("referencingPS with missing ps = (%v, %v), want (nil, nil)", pids, err)
		}
	})

	t.Run("incompatible", func(t *testing.T) {
		dir := t.TempDir()
		fakePS := filepath.Join(dir, "ps")

		if err := os.WriteFile(fakePS, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}

		t.Setenv("PATH", dir)

		pids, err := referencingPS(t.Context(), "/tmp/tg-test", "/tmp/tg-test/")
		if err != nil || len(pids) != 0 {
			t.Fatalf("referencingPS with failing ps = (%v, %v), want (nil, nil)", pids, err)
		}
	})
}
