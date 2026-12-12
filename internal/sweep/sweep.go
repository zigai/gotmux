// Package sweep force-kills processes that tmux test fixtures leave behind.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	pollInterval = 50 * time.Millisecond
	waitInterval = 20 * time.Millisecond
)

// Wait polls until no processes reference dir or ctx expires, reporting whether dir became clear.
func Wait(ctx context.Context, dir string) bool {
	cleanDir := filepath.Clean(dir)
	if dir == "" || cleanDir == string(filepath.Separator) {
		return true
	}

	prefix := cleanDir + string(filepath.Separator)

	ticker := time.NewTicker(waitInterval)
	defer ticker.Stop()

	for {
		pids, err := referencing(ctx, cleanDir, prefix)
		if err != nil {
			return false
		}

		if len(pids) == 0 {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// Kill sends SIGKILL to processes whose command line, environment, or working directory references
// dir and to every process group in groups, repeating until they exit or timeout passes. It returns
// the PIDs matched by directory scan, and omits a context because it runs during test cleanup after
// caller contexts have ended.
//
// contextcheck reads this directive from the declaration, which nolintlint cannot see.
//
//nolint:contextcheck,nolintlint // Cleanup must outlive every caller context.
func Kill(dir string, groups []int, timeout time.Duration) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cleanDir := filepath.Clean(dir)
	prefix := cleanDir + string(filepath.Separator)
	scanDir := dir != "" && cleanDir != string(filepath.Separator)
	seen := make(map[int]bool)

	var matched []int

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		var (
			pids []int
			err  error
		)

		if scanDir {
			pids, err = referencing(ctx, cleanDir, prefix)
			if err != nil {
				return matched, err
			}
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

func referencingPS(ctx context.Context, cleanDir string, prefix string) ([]int, error) {
	out, ok, err := runPS(ctx)
	if err != nil {
		return nil, err
	}

	if !ok {
		return nil, nil
	}

	return parsePSOutput(out, os.Getpid(), cleanDir, prefix)
}

func runPS(ctx context.Context) ([]byte, bool, error) {
	candidates := [][]string{
		{"-ww", "-A", "-o", "pid=", "-o", "args="},
	}
	if runtime.GOOS == "darwin" {
		candidates = append([][]string{
			{"-ww", "-A", "-E", "-o", "pid=", "-o", "args="},
		}, candidates...)
	}

	for _, args := range candidates {
		// Zombies drop their arguments, so a killed process stops matching once it has exited.
		out, err := exec.CommandContext(ctx, "ps", args...).Output()
		if err == nil {
			return out, true, nil
		}

		if ctx.Err() != nil {
			return nil, false, fmt.Errorf("list processes: %w", ctx.Err())
		}
	}

	return nil, false, nil
}

func parsePSOutput(out []byte, self int, cleanDir string, prefix string) ([]int, error) {
	var pids []int

	for line := range strings.Lines(string(out)) {
		field, args, _ := strings.Cut(strings.TrimSpace(line), " ")
		if field == "" || !matchesDirArgs(args, cleanDir, prefix) {
			continue
		}

		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("parse process list line %q: %w", line, err)
		}

		if pid > 1 && pid != self {
			pids = append(pids, pid)
		}
	}

	return pids, nil
}

func matchesDirArgs(args string, cleanDir string, prefix string) bool {
	if strings.Contains(args, prefix) {
		return true
	}

	for field := range strings.FieldsSeq(args) {
		if field == cleanDir || strings.HasSuffix(field, "="+cleanDir) {
			return true
		}
	}

	return false
}
