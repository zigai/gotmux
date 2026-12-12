package tmux

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

const defaultSocketBase = "/tmp"

var discoveryCache = &socketVerdicts{verdicts: map[string]socketVerdict{}}

type socketCandidate struct {
	path string
	info os.FileInfo
}

type socketVerdict struct {
	file           os.FileInfo
	refused        bool
	verifiedBinary string
}

type socketVerdicts struct {
	//exhaustruct:optional
	mu       sync.Mutex
	verdicts map[string]socketVerdict
}

type probeJob struct {
	slot      int
	candidate socketCandidate
	server    *Server
}

// DiscoverSockets searches standard tmux socket directories and returns absolute paths
// to all active tmux UNIX domain sockets owned by the current user.
func DiscoverSockets() ([]string, error) {
	var config Config

	servers, err := DiscoverServers(config)
	if err != nil {
		return nil, err
	}

	sockets := make([]string, 0, len(servers))
	for _, server := range servers {
		sockets = append(sockets, server.Endpoint().SocketPath)
	}

	return sockets, nil
}

// DiscoverServers searches for active tmux sockets on the host and returns configured [Server] instances.
// Results are remembered per socket file: a file that refused a connection is not
// dialed again, and a daemon verified with the same binary is not probed again,
// until a new socket file replaces it.
func DiscoverServers(baseCfg Config) ([]*Server, error) {
	candidates, err := socketCandidates(baseCfg)
	if err != nil {
		return nil, err
	}

	results := make([]*Server, len(candidates))
	verdicts := make(map[string]socketVerdict, len(candidates))

	pending, err := classifySocketCandidates(baseCfg, candidates, results, verdicts)
	if err != nil {
		return nil, err
	}

	probePendingSockets(pending, results, verdicts)

	servers := make([]*Server, 0, len(candidates))

	for _, s := range results {
		if s != nil {
			servers = append(servers, s)
		}
	}

	discoveryCache.replace(verdicts)

	return servers, nil
}

func classifySocketCandidates(
	baseCfg Config,
	candidates []socketCandidate,
	results []*Server,
	verdicts map[string]socketVerdict,
) ([]probeJob, error) {
	var pending []probeJob

	for i, candidate := range candidates {
		cached, known := discoveryCache.lookup(candidate)
		if known && cached.refused {
			verdicts[candidate.path] = cached

			continue
		}

		if err := dial(context.Background(), candidate.path); err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) {
				verdicts[candidate.path] = socketVerdict{
					file:           candidate.info,
					refused:        true,
					verifiedBinary: "",
				}
			}

			continue
		}

		cfg := baseCfg
		cfg.SocketPath = candidate.path
		cfg.SocketName = ""

		server, err := New(cfg)
		if err != nil {
			return nil, err
		}

		if known && cached.verifiedBinary == server.runner.binary {
			verdicts[candidate.path] = cached
			results[i] = server

			continue
		}

		pending = append(pending, probeJob{slot: i, candidate: candidate, server: server})
	}

	return pending, nil
}

func probePendingSockets(
	pending []probeJob,
	results []*Server,
	verdicts map[string]socketVerdict,
) {
	if len(pending) == 0 {
		return
	}

	if len(pending) == 1 {
		probeSingleSocket(pending[0], results, verdicts, nil)

		return
	}

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)

	sem := make(chan struct{}, min(len(pending), defaultConcurrent))

	for _, job := range pending {
		sem <- struct{}{}

		wg.Add(1)

		go func(j probeJob) {
			defer wg.Done()
			defer func() { <-sem }()

			probeSingleSocket(j, results, verdicts, &mu)
		}(job)
	}

	wg.Wait()
}

func probeSingleSocket(
	job probeJob,
	results []*Server,
	verdicts map[string]socketVerdict,
	mu *sync.Mutex,
) {
	if _, err := job.server.Probe(context.Background()); err != nil {
		return
	}

	verdict := socketVerdict{
		file:           job.candidate.info,
		refused:        false,
		verifiedBinary: job.server.runner.binary,
	}

	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}

	verdicts[job.candidate.path] = verdict
	results[job.slot] = job.server
}

func (c *socketVerdicts) lookup(candidate socketCandidate) (socketVerdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	verdict, ok := c.verdicts[candidate.path]
	// tmpfs reuses inode numbers, so a new socket file can share the old
	// identity; its bind time still differs.
	if !ok || !os.SameFile(verdict.file, candidate.info) ||
		!verdict.file.ModTime().Equal(candidate.info.ModTime()) {
		return socketVerdict{file: nil, refused: false, verifiedBinary: ""}, false
	}

	return verdict, true
}

func (c *socketVerdicts) replace(verdicts map[string]socketVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.verdicts = verdicts
}

func dial(ctx context.Context, path string) error {
	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("dial tmux socket: %w", err)
	}

	if err := conn.Close(); err != nil {
		return fmt.Errorf("close tmux socket: %w", err)
	}

	return nil
}

func socketCandidates(baseCfg Config) ([]socketCandidate, error) {
	dirs, err := socketDirs(baseCfg)
	if err != nil {
		return nil, err
	}

	sockets := []socketCandidate{}
	seen := map[string]bool{}

	for _, dir := range dirs {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("socket directory: %w", err)
		}

		if seen[dir] {
			continue
		}

		seen[dir] = true

		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}

		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				continue
			}

			if info.Mode()&os.ModeSocket != 0 {
				sockets = append(
					sockets,
					socketCandidate{path: filepath.Join(dir, entry.Name()), info: info},
				)
			}
		}
	}

	return sockets, nil
}

func socketDirs(baseCfg Config) ([]string, error) {
	uidDir := "tmux-" + strconv.Itoa(os.Getuid())

	var baseDir string

	tmuxDir, ok, err := envSocketDir(baseCfg, "TMUX_TMPDIR", uidDir, &baseDir)
	if err != nil {
		return nil, err
	}

	var dirs []string
	if ok {
		dirs = append(dirs, tmuxDir)
		if baseCfg.Env != nil {
			return dirs, nil
		}
	}

	if baseCfg.Env == nil {
		return append(
			dirs,
			filepath.Join(os.TempDir(), uidDir),
			filepath.Join(defaultSocketBase, uidDir),
		), nil
	}

	tmpDir, ok, err := envSocketDir(baseCfg, "TMPDIR", uidDir, &baseDir)
	if err != nil {
		return nil, err
	}

	if ok {
		dirs = append(dirs, tmpDir)
	}

	return append(dirs, filepath.Join(defaultSocketBase, uidDir)), nil
}

func envSocketDir(
	baseCfg Config,
	key string,
	uidDir string,
	baseDir *string,
) (string, bool, error) {
	raw, ok, err := envLookup(baseCfg.Env, key)
	if err != nil || !ok || raw == "" {
		return "", false, err
	}

	if filepath.IsAbs(raw) {
		return filepath.Join(raw, uidDir), true, nil
	}

	if *baseDir == "" {
		wd, err := resolveBaseDir(baseCfg.Dir)
		if err != nil {
			return "", false, err
		}

		*baseDir = wd
	}

	return filepath.Join(resolveTempDir(*baseDir, raw), uidDir), true, nil
}
