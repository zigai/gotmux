//go:build linux

package sweep

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func referencing(ctx context.Context, cleanDir string, prefix string) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}

	pids, ok := referencingProc(cleanDir, prefix)
	if ok {
		return pids, nil
	}

	return referencingPS(ctx, cleanDir, prefix)
}

func referencingProc(cleanDir string, prefix string) ([]int, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}

	resolvedDir := cleanDir
	resolvedPrefix := prefix

	if eval, err := filepath.EvalSymlinks(cleanDir); err == nil && eval != cleanDir {
		resolvedDir = eval
		resolvedPrefix = eval + string(filepath.Separator)
	}

	self := os.Getpid()

	var pids []int

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == self {
			continue
		}

		procDir := "/proc/" + entry.Name()
		if isZombieOrDead(procDir) {
			continue
		}

		if procMatchesDir(procDir, cleanDir, prefix, resolvedDir, resolvedPrefix) {
			pids = append(pids, pid)
		}
	}

	return pids, true
}

func isZombieOrDead(procDir string) bool {
	data, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return true
	}

	idx := bytes.LastIndexByte(data, ')')
	if idx < 0 || idx+2 >= len(data) {
		return false
	}

	state := data[idx+2]

	return state == 'Z' || state == 'X'
}

func procMatchesDir(
	procDir string,
	cleanDir string,
	prefix string,
	resolvedDir string,
	resolvedPrefix string,
) bool {
	if data, err := os.ReadFile(filepath.Join(procDir, "cmdline")); err == nil &&
		matchesNULList(data, cleanDir, prefix, false) {
		return true
	}

	if data, err := os.ReadFile(filepath.Join(procDir, "environ")); err == nil &&
		matchesNULList(data, cleanDir, prefix, true) {
		return true
	}

	if cwd, err := os.Readlink(filepath.Join(procDir, "cwd")); err == nil {
		if cwd == cleanDir || strings.HasPrefix(cwd, prefix) ||
			cwd == resolvedDir || strings.HasPrefix(cwd, resolvedPrefix) {
			return true
		}
	}

	return false
}

func matchesNULList(data []byte, cleanDir string, prefix string, isEnv bool) bool {
	for item := range bytes.SplitSeq(data, []byte{0}) {
		if len(item) == 0 {
			continue
		}

		s := string(item)
		if strings.Contains(s, prefix) {
			return true
		}

		if isEnv {
			if _, val, ok := strings.Cut(s, "="); ok && val == cleanDir {
				return true
			}
		} else if s == cleanDir {
			return true
		}
	}

	return false
}
