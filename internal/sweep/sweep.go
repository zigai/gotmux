// Package sweep force-kills processes that tmux test fixtures leave behind.
package sweep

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
	"time"
)

const pollInterval = 50 * time.Millisecond

// Kill sends SIGKILL to processes whose command line references a path inside dir and to every
// process group in groups, repeating until they exit or timeout passes. It returns the PIDs
// matched by command line, and omits a context because it runs during test cleanup after caller
// contexts have ended.
//
// contextcheck reads this directive from the declaration, which nolintlint cannot see.
//
//nolint:contextcheck,nolintlint // Cleanup must outlive every caller context.
func Kill(dir string, groups []int, timeout time.Duration) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	prefix := filepath.Clean(dir) + string(filepath.Separator)
	seen := make(map[int]bool)

	var matched []int

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		pids, err := referencing(ctx, prefix)
		if err != nil {
			return matched, err
		}

		for _, pid := range pids {
			if !seen[pid] {
				seen[pid] = true
				matched = append(matched, pid)
			}
		}

		live, err := signal(pids, groups)
		if err != nil {
			return matched, err
		}

		if live == 0 {
			return matched, nil
		}

		select {
		case <-ctx.Done():
			return matched, fmt.Errorf(
				"processes %v or groups %v outlived SIGKILL: %w",
				pids,
				groups,
				ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

func signal(pids []int, groups []int) (int, error) {
	live := 0

	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				continue
			}

			return live, fmt.Errorf("kill process %d: %w", pid, err)
		}

		live++
	}

	for _, group := range groups {
		// kill(0) signals this process's own group and kill(-1) signals every process.
		if group <= 1 {
			continue
		}

		if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				continue
			}

			return live, fmt.Errorf("kill process group %d: %w", group, err)
		}

		live++
	}

	return live, nil
}

func referencing(ctx context.Context, prefix string) ([]int, error) {
	// Zombies drop their arguments, so a killed process stops matching once it has exited.
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-A", "-o", "pid=", "-o", "args=").Output()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}

	self := os.Getpid()

	var pids []int

	for line := range strings.Lines(string(out)) {
		field, args, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.Contains(args, prefix) {
			continue
		}

		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("parse process list line %q: %w", line, err)
		}

		if pid != self {
			pids = append(pids, pid)
		}
	}

	return pids, nil
}
