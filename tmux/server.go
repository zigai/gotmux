package tmux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/zigai/gotmux/internal/wire"
)

// TransportSupport describes library execution paths, independent of daemon
// version, target validity, and command-specific argument restrictions.
type TransportSupport struct {
	RawCommands    bool
	ScalarReads    bool
	Capture        bool
	BinaryInput    bool
	InteractiveUI  bool
	TerminalAttach bool
}

// Endpoint records the exact socket selection parameters.
// Preserves raw values rather than resolving canonical paths to avoid equating distinct daemons.
type Endpoint struct {
	// SocketPath is the explicit path to the UNIX domain socket (-S flag).
	SocketPath string

	// SocketName is the short socket name (-L flag), e.g. "default".
	SocketName string

	// TempDir is the base directory containing named sockets (TMUX_TMPDIR or /tmp).
	TempDir string

	// UID is the user ID owning the tmux socket directory (tmux-<uid>).
	UID int
}

// Server represents an explicitly configured tmux server target.
// Subprocess operations are concurrency-safe and throttled by [Limits.Concurrent].
type Server struct {
	config         Config
	endpoint       Endpoint
	runner         *runner
	conn           *Connection
	bound          *ServerIdentity
	lifetime       *Connection
	baseAllowStart []string
	baseNoStart    []string
}

// String returns a human-readable representation of the endpoint socket path.
// For named sockets, this formats the expected path as TempDir/tmux-UID/SocketName.
func (e Endpoint) String() string {
	if e.SocketPath != "" {
		return e.SocketPath
	}

	return filepath.Join(e.TempDir, "tmux-"+strconv.Itoa(e.UID), e.SocketName)
}

// ResolveEndpoint computes the canonical tmux [Endpoint] that [New] would target for cfg
// without resolving binaries, checking working directory permissions, or allocating a [Server].
func ResolveEndpoint(cfg Config) (Endpoint, error) {
	if cfg.SocketPath != "" && cfg.SocketName != "" {
		return Endpoint{}, invalid("choose SocketPath or SocketName")
	}

	return selectEndpoint(
		cfg,
		func(key string) (string, bool, error) { return envLookup(cfg.Env, key) },
		func() (string, error) { return resolveBaseDir(cfg.Dir) },
	)
}

// New validates and freezes configuration into an immutable [Server] handle.
// It never spawns a process, creates files, or contacts a daemon.
func New(cfg Config) (*Server, error) {
	limits, err := normalizeLimits(cfg.Limits)
	if err != nil {
		return nil, err
	}

	cfg.Limits = limits
	if err := validateRootConfig(&cfg); err != nil {
		return nil, err
	}

	var env []string
	if cfg.Env == nil {
		env = os.Environ()
	} else {
		env = append([]string{}, cfg.Env...)
	}

	vars, err := parseEnvList(env)
	if err != nil {
		return nil, err
	}

	dir, err := resolveDir(cfg.Dir)
	if err != nil {
		return nil, err
	}

	binary := cfg.Binary
	if binary == "" {
		binary = "tmux"
	}

	binary, err = lookPath(binary, vars["PATH"], dir)
	if err != nil {
		return nil, err
	}

	endpoint, env, err := resolveEndpoint(cfg, vars, dir, env)
	if err != nil {
		return nil, err
	}

	configFile, err := resolveConfigFile(cfg.ConfigFile, dir)
	if err != nil {
		return nil, err
	}

	cfg.Binary = binary
	cfg.Dir = dir
	cfg.Env = env
	cfg.ConfigFile = configFile

	s := &Server{
		config:         cfg,
		endpoint:       endpoint,
		runner:         newRunner(binary, env, dir, limits.Concurrent),
		conn:           nil,
		bound:          nil,
		lifetime:       nil,
		baseAllowStart: nil,
		baseNoStart:    nil,
	}
	s.baseAllowStart = buildBaseArgs(cfg, endpoint, true)
	s.baseNoStart = buildBaseArgs(cfg, endpoint, false)

	return s, nil
}

// String returns a diagnostic summary of the server, including its target socket.
func (s *Server) String() string {
	if s == nil {
		return "tmux.Server(<invalid>)"
	}

	return fmt.Sprintf("tmux.Server(%s)", s.endpoint.String())
}

// Endpoint returns an immutable copy of the socket selection parameters.
func (s *Server) Endpoint() Endpoint {
	if s == nil {
		return Endpoint{SocketPath: "", SocketName: "", TempDir: "", UID: 0}
	}

	return s.endpoint
}

// Limits returns the active resource limits governing this server's operations.
func (s *Server) Limits() Limits {
	if s == nil {
		return Limits{}
	}

	return s.config.Limits
}

// Transport reports whether operations on this server execute via independent
// short-lived [TransportSubprocess] calls or over a persistent [TransportControl] wire connection.
func (s *Server) Transport() Transport {
	if s != nil && s.conn != nil {
		return TransportControl
	}

	return TransportSubprocess
}

// ViaSubprocess returns a copy of this server that runs commands through a separate
// tmux subprocess instead of a control connection. It keeps any daemon identity and
// control-connection lifetime binding.
func (s *Server) ViaSubprocess() (*Server, error) {
	if s == nil || s.runner == nil {
		return nil, opError("Server.ViaSubprocess", ErrInvalidHandle)
	}

	if s.lifetime != nil {
		if err := s.lifetime.closedError(); err != nil {
			return nil, opError("Server.ViaSubprocess", err)
		}
	}

	if s.conn != nil {
		return s.conn.SubprocessServer(), nil
	}

	return s, nil
}

// Support reports transport restrictions without contacting tmux.
func (s *Server) Support() TransportSupport {
	subprocess := s != nil && s.runner != nil && s.conn == nil

	return TransportSupport{
		RawCommands: subprocess, ScalarReads: subprocess, Capture: subprocess,
		BinaryInput: subprocess, InteractiveUI: subprocess, TerminalAttach: subprocess,
	}
}

// RecreateSocket sends SIGUSR1 to the active tmux daemon process requesting that it
// recreate its listening socket file.
//
// It requires an active running daemon and fails with [ErrNoServer] if no daemon is listening.
func (s *Server) RecreateSocket(ctx context.Context) error {
	return s.signalDaemon(ctx, "Server.RecreateSocket", syscall.SIGUSR1)
}

// ToggleLogging sends SIGUSR2 to the active tmux daemon process toggling debug logging on or off.
//
// It requires an active running daemon and fails with [ErrNoServer] if no daemon is listening.
func (s *Server) ToggleLogging(ctx context.Context) error {
	return s.signalDaemon(ctx, "Server.ToggleLogging", syscall.SIGUSR2)
}

func (s *Server) signalDaemon(ctx context.Context, opName string, sig syscall.Signal) error {
	if s == nil || s.runner == nil {
		return opError(opName, ErrInvalidHandle)
	}

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return opError(opName, err)
	}
	defer op.close()

	srvInfo, err := s.verifiedInfo(opCtx, op)
	if err != nil {
		return opError(opName, err)
	}

	info := srvInfo.Identity
	if info.PID <= 0 {
		return opError(opName, ErrNoServer)
	}

	proc, err := os.FindProcess(info.PID)
	if err != nil {
		return opError(opName, err)
	}

	return opError(opName, proc.Signal(sig))
}

func (s *Server) baseArgs(allowStart bool) []string {
	if !allowStart || s.bound != nil {
		if s.baseNoStart != nil {
			return s.baseNoStart
		}

		return buildBaseArgs(s.config, s.endpoint, false)
	}

	if s.baseAllowStart != nil {
		return s.baseAllowStart
	}

	return buildBaseArgs(s.config, s.endpoint, true)
}

func buildBaseArgs(cfg Config, endpoint Endpoint, allowStart bool) []string {
	const defaultBaseArgsCap = 8

	args := make([]string, 0, defaultBaseArgsCap)
	if cfg.UTF8 != UTF8Omit {
		args = append(args, "-u")
	}

	if cfg.Colors256 {
		args = append(args, "-2")
	}

	if cfg.LoginShell {
		args = append(args, "-l")
	}

	switch cfg.LogLevel {
	case LogLevelVerbose:
		args = append(args, "-v")
	case LogLevelDebug:
		args = append(args, "-vv")
	case LogLevelNone:
	}

	if len(cfg.TerminalFeatures) > 0 {
		args = append(args, "-T", strings.Join(cfg.TerminalFeatures, ","))
	}

	if !allowStart {
		args = append(args, "-N")
	}

	if endpoint.SocketPath != "" {
		args = append(args, "-S", endpoint.SocketPath)
	} else {
		args = append(args, "-L", endpoint.SocketName)
	}

	if cfg.ConfigFile != "" {
		args = append(args, "-f", cfg.ConfigFile)
	}

	return slices.Clip(args)
}

func selectEndpoint(
	cfg Config,
	getEnv func(string) (string, bool, error),
	getDir func() (string, error),
) (Endpoint, error) {
	endpoint := Endpoint{SocketPath: "", SocketName: "", TempDir: "", UID: os.Getuid()}

	switch {
	case cfg.SocketPath != "":
		if !filepath.IsAbs(cfg.SocketPath) || strings.ContainsRune(cfg.SocketPath, 0) {
			return Endpoint{}, invalid("absolute SocketPath required")
		}

		endpoint.SocketPath = cfg.SocketPath

		return endpoint, nil
	case cfg.SocketName != "":
		if !validSocketName(cfg.SocketName) {
			return Endpoint{}, invalid("SocketName")
		}

		endpoint.SocketName = cfg.SocketName
	default:
		done, err := selectEnvEndpoint(getEnv, &endpoint)
		if err != nil || done {
			return endpoint, err
		}
	}

	tmpDir, err := selectEndpointTempDir(getEnv, getDir)
	if err != nil {
		return Endpoint{}, err
	}

	endpoint.TempDir = tmpDir

	return endpoint, nil
}

func selectEnvEndpoint(
	getEnv func(string) (string, bool, error),
	endpoint *Endpoint,
) (bool, error) {
	tmuxVar, hasTmux, err := getEnv("TMUX")
	if err != nil {
		return false, err
	}

	if !hasTmux || tmuxVar == "" {
		endpoint.SocketName = "default"

		return false, nil
	}

	paneVar, _, err := getEnv("TMUX_PANE")
	if err != nil {
		return false, err
	}

	hint, err := ParseTmuxVars(TmuxVars{TMUX: tmuxVar, TMUXPane: paneVar})
	if err != nil {
		return false, err
	}

	endpoint.SocketPath = hint.SocketPath

	return true, nil
}

func selectEndpointTempDir(
	getEnv func(string) (string, bool, error),
	getDir func() (string, error),
) (string, error) {
	tmpVar, _, err := getEnv("TMUX_TMPDIR")
	if err != nil {
		return "", err
	}

	if tmpVar == "" || filepath.IsAbs(tmpVar) {
		return resolveTempDir("", tmpVar), nil
	}

	dir, err := getDir()
	if err != nil {
		return "", err
	}

	return resolveTempDir(dir, tmpVar), nil
}

func resolveBaseDir(dir string) (string, error) {
	if strings.ContainsRune(dir, 0) {
		return "", invalid("Dir")
	}

	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("working directory: %w", err)
		}

		return wd, nil
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("absolute directory: %w", err)
	}

	return abs, nil
}

func envLookup(env []string, key string) (string, bool, error) {
	if env == nil {
		v, ok := os.LookupEnv(key)

		return v, ok, nil
	}

	prefix := key + "="
	found := false
	value := ""

	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" || strings.ContainsRune(entry, 0) {
			return "", false, invalid("malformed environment entry")
		}

		if strings.HasPrefix(entry, prefix) {
			if found {
				return "", false, invalid("duplicate environment key")
			}

			found = true
			value = entry[len(prefix):]
		}
	}

	return value, found, nil
}

func resolveDir(dir string) (string, error) {
	if strings.ContainsRune(dir, 0) {
		return "", invalid("Dir")
	}

	var err error
	if dir == "" {
		dir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("working directory: %w", err)
		}
	} else {
		dir, err = filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("absolute directory: %w", err)
		}
	}

	st, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("stat directory: %w", err)
	}

	if !st.IsDir() {
		return "", invalid("Dir is not a directory")
	}

	return dir, nil
}

func validateRootConfig(cfg *Config) error {
	if strings.ContainsRune(cfg.Binary, 0) {
		return invalid("Binary")
	}

	if strings.ContainsRune(cfg.Dir, 0) {
		return invalid("Dir")
	}

	if cfg.SocketPath != "" && cfg.SocketName != "" {
		return invalid("choose SocketPath or SocketName")
	}

	if cfg.UTF8 > UTF8Omit {
		return invalid("utf8 mode")
	}

	if cfg.LogLevel > LogLevelDebug {
		return invalid("log level")
	}

	for _, feat := range cfg.TerminalFeatures {
		if feat == "" || !wire.ValidString(feat) || strings.ContainsAny(feat, " \t\r\n,\x00") {
			return invalid("terminal feature")
		}
	}

	cfg.TerminalFeatures = append([]string{}, cfg.TerminalFeatures...)

	return nil
}

func validSocketName(name string) bool {
	return !strings.ContainsAny(name, "/\x00") && name != "." && name != ".."
}

func resolveTempDir(dir string, tmp string) string {
	if tmp == "" {
		tmp = "/tmp"
	}

	if !filepath.IsAbs(tmp) {
		tmp = filepath.Join(dir, tmp)
	}

	return tmp
}

func resolveEndpoint(
	cfg Config,
	vars map[string]string,
	dir string,
	env []string,
) (Endpoint, []string, error) {
	endpoint, err := selectEndpoint(
		cfg,
		func(key string) (string, bool, error) {
			v, ok := vars[key]

			return v, ok, nil
		},
		func() (string, error) { return dir, nil },
	)
	if err != nil {
		return Endpoint{}, nil, err
	}

	if endpoint.SocketName != "" {
		env = replaceEnv(env, "TMUX_TMPDIR", endpoint.TempDir)
	}

	return endpoint, env, nil
}

func (s *Server) resolvePath(path string) string {
	if s == nil || path == "" || filepath.IsAbs(path) || s.config.Dir == "" {
		return path
	}

	return filepath.Join(s.config.Dir, path)
}

func resolveConfigFile(file string, dir string) (string, error) {
	if file == "" {
		return "", nil
	}

	if strings.ContainsRune(file, 0) {
		return "", invalid("ConfigFile")
	}

	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}

	return file, nil
}
