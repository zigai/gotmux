package tmux

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/zigai/gotmux/internal/wire"
)

const (
	PaneDirectionAbove PaneDirection = iota
	PaneDirectionBelow
	PaneDirectionLeft
	PaneDirectionRight
)

// PaneDirection identifies a neighboring pane relative to a target pane.
type PaneDirection uint8

type (
	// UnlinkOptions configures unlinking a window from a session slot.
	//
	//exhaustruct:optional
	UnlinkOptions struct {
		// Force allows unlinking even if this is the last link to the window (-k flag).
		// By default, tmux rejects unlinking a window's only link to prevent accidental
		// destruction of running processes. Setting Force permits that destruction.
		Force bool
	}

	// RespawnOptions configures re-executing a command in an existing window or pane.
	//
	//exhaustruct:optional
	RespawnOptions struct {
		// Program specifies the new command. Zero value re-runs the stored respawn command.
		Program Program

		// Dir specifies the working directory for the process.
		Dir string

		// Env specifies environment variable overrides for the respawned process via an execution wrapper.
		Env map[string]string

		// TmuxEnv specifies environment variables set natively via tmux -e flags.
		TmuxEnv map[string]string

		// KillRunning kills the process if still running (-k flag).
		KillRunning bool

		// PreserveEnvironment requests reusing the original process environment instead of the session environment.
		// tmux does not retain that environment; setting this returns ErrUnsupported without respawning.
		// Use Env or TmuxEnv to supply explicit overrides instead.
		PreserveEnvironment bool
	}

	// LinkOptions configures linking an existing window into another session.
	//
	//exhaustruct:optional
	LinkOptions struct {
		// Index selects an exact slot; nil chooses the first free slot at or above base-index.
		Index *int

		// Select controls whether the linked window becomes active in the target session.
		Select bool

		// Replace permits replacing any window already occupying the target slot (-k flag).
		Replace bool
	}

	// JoinOptions configures joining a source pane into another window beside a target pane.
	//
	//exhaustruct:optional
	JoinOptions struct {
		// Direction specifies vertical (top/bottom) or horizontal (side-by-side) split.
		Direction Direction

		// Size specifies dimensions in character cells or percentage.
		Size SplitSize

		// Before places the pane before (above or left of) the target pane (-b flag).
		Before bool

		// FullSize creates the new split across the full width or height of the window (-f flag).
		FullSize bool

		// Select controls whether the joined pane gains focus immediately.
		Select bool
	}

	// BreakOptions configures breaking a pane out of its window into a new standalone window.
	//
	//exhaustruct:optional
	BreakOptions struct {
		// Index optionally specifies the slot index for the new window.
		Index *int

		// Name optionally specifies the name for the new window.
		// Backslashes, control bytes, and invalid UTF-8 are rejected.
		Name string

		// Select controls whether the new window gains focus immediately.
		Select bool
	}

	// PipeOptions configures piping pane terminal I/O to/from a shell command.
	//
	//exhaustruct:optional
	PipeOptions struct {
		// OnlyIfNotPiped avoids starting if a pipe is already open (-o flag).
		OnlyIfNotPiped bool

		// Input connects the shell command's stdout to the pane (-I flag).
		// Anything the command prints is written to the pane as if it were typed.
		Input bool

		// Output connects the pane's output to the shell command's stdin (-O flag).
		// Any output produced in the pane is piped into the shell command.
		// When neither Input nor Output is specified, native tmux defaults to Output.
		Output bool
	}
)

func (s *Server) endpointAction(
	ctx context.Context,
	label string,
	name string,
	args ...string,
) error {
	return s.endpointActionFrom(ctx, label, s.begin, name, args...)
}

func (s *Server) endpointActionFrom(
	ctx context.Context,
	label string,
	begin func(context.Context) (context.Context, *operation, error),
	name string,
	args ...string,
) error {
	opCtx, op, err := begin(ctx)
	if err != nil {
		return opError(label, err)
	}
	defer op.close()

	_, err = s.execute(opCtx, op, emptyPlan(command(name, args...)), s.serverGuard(), nil)

	return opError(label, err)
}

// Kill explicitly terminates the entire tmux server daemon and all sessions/windows/panes managed by it.
// This is an explicit administrative action; normal cleanup of a [Connection] or [Server] never invokes it.
func (s *Server) Kill(ctx context.Context) error {
	return s.endpointAction(ctx, "Server.Kill", "kill-server")
}

// KillOtherSessions terminates all sessions on the server except the target session.
func (s *Server) KillOtherSessions(ctx context.Context, target SessionID) error {
	if !target.Valid() {
		return opError("Server.KillOtherSessions", invalid("target session"))
	}

	return s.endpointAction(
		ctx,
		"Server.KillOtherSessions",
		"kill-session",
		"-a",
		"-t",
		string(target),
	)
}

// Kill terminates this session and all windows that have no remaining links in other sessions.
func (s Session) Kill(ctx context.Context) error {
	return s.h.act(ctx, "Session.Kill", "kill-session", "-t", s.h.id)
}

// Rename changes the human-readable name of this session.
// Session names cannot contain colons or periods.
func (s Session) Rename(ctx context.Context, name string) error {
	if err := sessionName(name, false); err != nil {
		return opError("Session.Rename", err)
	}

	return s.h.act(
		ctx,
		"Session.Rename",
		"rename-session",
		"-t",
		s.h.id,
		"--",
		wire.LiteralFormat(name),
	)
}

// LockScreen locks this session by running the lock-command on attached clients.
func (s Session) LockScreen(ctx context.Context) error {
	return s.h.act(ctx, "Session.LockScreen", "lock-session", "-t", s.h.id)
}

// RenumberWindows renumbers all windows in this session in sequential order,
// respecting the base-index option (-r flag).
func (s Session) RenumberWindows(ctx context.Context) error {
	return s.h.act(ctx, "Session.RenumberWindows", "move-window", "-r", "-t", s.h.id+":")
}

// KillOtherWindows terminates all windows in this session except the currently active window.
func (s Session) KillOtherWindows(ctx context.Context) error {
	return s.h.act(ctx, "Session.KillOtherWindows", "kill-window", "-a", "-t", s.h.id+":")
}

// ClearAlerts clears alerts (bell, activity, or silence) in all windows linked to this session (-C flag).
func (s Session) ClearAlerts(ctx context.Context) error {
	return s.h.act(ctx, "Session.ClearAlerts", "kill-session", "-C", "-t", s.h.id)
}

// Rename changes the title/name of this window.
// Backslashes, control bytes, and invalid UTF-8 are rejected.
func (w Window) Rename(ctx context.Context, name string) error {
	if err := windowName(name); err != nil {
		return opError("Window.Rename", err)
	}

	v, err := literal(name)
	if err != nil {
		return opError("Window.Rename", err)
	}

	return w.h.act(ctx, "Window.Rename", "rename-window", "-t", w.h.id, "--", v)
}

// Kill destroys the shared window object across ALL sessions where it is linked.
// To remove the window from only one session without killing it globally,
// use [WindowLink.Unlink].
func (w Window) Kill(ctx context.Context) error {
	return w.h.act(ctx, "Window.Kill", "kill-window", "-t", w.h.id)
}

// Rotate rotates the positions of the panes within this window upward or downward.
// If reverse is true, panes rotate downward (-D flag); otherwise upward (-U flag).
func (w Window) Rotate(ctx context.Context, reverse bool) error {
	flag := "-U"
	if reverse {
		flag = "-D"
	}

	return w.h.act(ctx, "Window.Rotate", "rotate-window", "-t", w.h.id, flag)
}

// Kill terminates this pane and sends SIGHUP to its child process.
func (p Pane) Kill(ctx context.Context) error {
	return p.h.act(ctx, "Pane.Kill", "kill-pane", "-t", p.h.id)
}

// Select gives user focus to this pane within its window.
func (p Pane) Select(ctx context.Context) error {
	return p.h.act(ctx, "Pane.Select", "select-pane", "-t", p.h.id)
}

// SetTitle updates the pane's title string (#{pane_title}).
func (p Pane) SetTitle(ctx context.Context, title string) error {
	v, err := literal(title)
	if err != nil {
		return opError("Pane.SetTitle", err)
	}

	return p.h.act(ctx, "Pane.SetTitle", "select-pane", "-t", p.h.id, "-T", v)
}

// SetInputEnabled enables or disables keyboard and mouse input transmission to this pane.
// Disabling input prevents keystrokes from reaching the child process while allowing output to stream.
func (p Pane) SetInputEnabled(ctx context.Context, enabled bool) error {
	flag := "-d"
	if enabled {
		flag = "-e"
	}

	return p.h.act(ctx, "Pane.SetInputEnabled", "select-pane", "-t", p.h.id, flag)
}

// ClearHistory removes and clears the scrollback history for this pane.
func (p Pane) ClearHistory(ctx context.Context) error {
	return p.h.act(ctx, "Pane.ClearHistory", "clear-history", "-t", p.h.id)
}

// Select switches the active window in its session to this window using default options.
func (w Window) Select(ctx context.Context) error {
	return w.SelectWith(ctx, SelectWindowOptions{})
}

// Select switches the active/focused window in this session to this link slot.
func (l WindowLink) Select(ctx context.Context) error {
	return l.act(ctx, "WindowLink.Select", "select-window", "-t", l.target())
}

// Unlink removes only this observed membership from the session.
// By default, tmux rejects unlinking a window if this is its last remaining link;
// use [WindowLink.UnlinkWith] with Force: true to explicitly permit that destruction.
func (l WindowLink) Unlink(ctx context.Context) error {
	return l.UnlinkWith(ctx, UnlinkOptions{})
}

// UnlinkWith removes this window link from its session slot using explicit options.
func (l WindowLink) UnlinkWith(ctx context.Context, opts UnlinkOptions) error {
	args := []string{"-t", l.target()}
	if opts.Force {
		args = append(args, "-k")
	}

	return l.act(ctx, "WindowLink.Unlink", "unlink-window", args...)
}

// LastWindow selects the previously active window in this session.
func (s Session) LastWindow(ctx context.Context) error {
	return s.h.act(ctx, "Session.LastWindow", "last-window", "-t", s.h.id)
}

// LastPane selects the previously active pane in this window.
func (w Window) LastPane(ctx context.Context) error {
	return w.h.act(ctx, "Window.LastPane", "last-pane", "-t", w.h.id)
}

// SelectLayout applies a named layout arrangement to the panes in this window.
func (w Window) SelectLayout(ctx context.Context, layout Layout) error {
	if layout == "" || !wire.ValidString(string(layout)) {
		return opError("Window.SelectLayout", invalid("layout"))
	}

	return w.h.act(ctx, "Window.SelectLayout", "select-layout", "-t", w.h.id, "--", string(layout))
}

// NextLayout cycles this window to the next preset layout arrangement.
func (w Window) NextLayout(ctx context.Context) error {
	return w.h.act(ctx, "Window.NextLayout", "select-layout", "-t", w.h.id, "-n")
}

// PreviousLayout cycles this window to the previous preset layout arrangement.
func (w Window) PreviousLayout(ctx context.Context) error {
	return w.h.act(ctx, "Window.PreviousLayout", "select-layout", "-t", w.h.id, "-p")
}

// Resize sets the window's total dimensions in character cells.
func (w Window) Resize(ctx context.Context, size Size) error {
	args, err := resizeArgs(w.h.id, size)
	if err != nil {
		return opError("Window.Resize", err)
	}

	return w.h.act(ctx, "Window.Resize", "resize-window", args...)
}

// Resize sets the pane's dimensions in character cells.
func (p Pane) Resize(ctx context.Context, size Size) error {
	args, err := resizeArgs(p.h.id, size)
	if err != nil {
		return opError("Pane.Resize", err)
	}

	return p.h.act(ctx, "Pane.Resize", "resize-pane", args...)
}

func resizeArgs(id string, size Size) ([]string, error) {
	if !size.valid() || size.Width == 0 && size.Height == 0 {
		return nil, invalid("size")
	}

	args := []string{"-t", id}
	if size.Width > 0 {
		args = append(args, "-x", strconv.Itoa(size.Width))
	}

	if size.Height > 0 {
		args = append(args, "-y", strconv.Itoa(size.Height))
	}

	return args, nil
}

// ToggleZoom toggles whether this pane is zoomed to fill the entire window (-Z flag).
func (p Pane) ToggleZoom(ctx context.Context) error {
	return p.h.act(ctx, "Pane.ToggleZoom", "resize-pane", "-t", p.h.id, "-Z")
}

func tmuxEnvFlags(env map[string]string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(env))
	for k, v := range env {
		if !envName(k) || !wire.ValidString(v) {
			return nil, invalid("tmux environment")
		}

		keys = append(keys, k)
	}

	slices.Sort(keys)

	const envArgsPerVar = 2

	args := make([]string, 0, len(keys)*envArgsPerVar)
	for _, k := range keys {
		args = append(args, "-e", k+"="+env[k])
	}

	return args, nil
}

func respawnArgs(target string, opts RespawnOptions) ([]string, error) {
	if opts.PreserveEnvironment {
		return nil, unsupported(
			"preserving the original process environment; use explicit environment overrides",
		)
	}

	extra, argv, err := programArgs(opts.Dir, opts.Env, opts.Program)
	if err != nil {
		return nil, err
	}

	args := []string{"-t", target}
	if opts.KillRunning {
		args = append(args, "-k")
	}

	tmuxEnvArgs, err := tmuxEnvFlags(opts.TmuxEnv)
	if err != nil {
		return nil, err
	}

	args = append(args, tmuxEnvArgs...)
	args = append(args, extra...)

	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
	}

	return args, nil
}

func respawn(ctx context.Context, label string, h handle, name string, opts RespawnOptions) error {
	opts.Dir = h.server.resolvePath(opts.Dir)

	args, err := respawnArgs(h.id, opts)
	if err != nil {
		return opError(label, err)
	}

	return h.act(ctx, label, name, args...)
}

// Respawn re-executes the command in this pane, replacing the existing or dead process.
// Unlike pane creation where a zero Program executes the default shell, Respawn with
// a zero Program requests tmux's previously stored respawn command.
func (p Pane) Respawn(ctx context.Context, opts RespawnOptions) error {
	return respawn(ctx, "Pane.Respawn", p.h, "respawn-pane", opts)
}

// Respawn re-executes the command in the window's initial pane.
func (w Window) Respawn(ctx context.Context, opts RespawnOptions) error {
	return respawn(ctx, "Window.Respawn", w.h, "respawn-window", opts)
}

func linkTarget(s Session, index *int) (string, error) {
	if err := s.h.check(); err != nil {
		return "", err
	}

	target := s.h.id + ":"

	if index != nil {
		if *index < 0 || *index > 1<<30 {
			return "", invalid("index")
		}

		target += strconv.Itoa(*index)
	}

	return target, nil
}

// Link creates a new link to this window in session s at the specified slot index.
// A nil Index chooses a free slot. Returns a handle for the confirmed destination slot.
func (w Window) Link(ctx context.Context, s Session, opts LinkOptions) (WindowLink, error) {
	target, err := linkTarget(s, opts.Index)
	if err != nil {
		return WindowLink{}, opError("Window.Link", err)
	}

	if opts.Index == nil && opts.Replace {
		return WindowLink{}, opError("Window.Link", invalid("Replace requires an explicit index"))
	}

	args := []string{"-s", w.h.id, "-t", target}
	if !opts.Select {
		args = append(args, "-d")
	}

	if opts.Replace {
		args = append(args, "-k")
	}

	opCtx, op, err := beginHandles(ctx, &w.h, &s.h)
	if err != nil {
		return WindowLink{}, opError("Window.Link", err)
	}
	defer op.close()

	return mutateLink(opCtx, "Window.Link", op, w.h, w.h.guard(), "link-window", args, target)
}

func mutateLink(
	ctx context.Context,
	label string,
	op *operation,
	h handle,
	g *guard,
	name string,
	args []string,
	target string,
) (WindowLink, error) {
	if strings.HasSuffix(target, ":") {
		index, err := freeWindowIndex(ctx, label, op, h.server, h.origin, target)
		if err != nil {
			return WindowLink{}, opError(label, err)
		}

		target += strconv.Itoa(index)

		for i := range args {
			if args[i] == "-t" {
				args[i+1] = target
				break
			}
		}
	}

	nodes := []wireNode{
		leaf(command(name, args...)),
		leaf(
			command(
				"display-message",
				"-p",
				"-t",
				target,
				wire.RecordFormat(fieldsFor(ObjectKindWindow)),
			),
		),
	}

	r, err := h.server.execute(
		ctx,
		op,
		plan{nodes: nodes, mode: replyRecords, allowStart: false},
		g,
		nil,
	)
	if err != nil {
		return WindowLink{}, opError(label, err)
	}

	return parseLinkedWindow(label, h, target, r.Stdout)
}

func parseLinkedWindow(label string, h handle, target string, data []byte) (WindowLink, error) {
	rows, err := parseRaw(data, fieldsFor(ObjectKindWindow), "link")
	if err != nil || len(rows) != 1 {
		if err == nil {
			err = ErrProtocol
		}

		return WindowLink{}, afterError(label, err)
	}

	_, link, err := h.server.decodeWindow(rows[0], &h.origin)
	if err != nil {
		return WindowLink{}, afterError(label, err)
	}

	if string(link.WindowID) != h.id ||
		string(link.SessionID)+":"+strconv.Itoa(link.Index) != target {
		return WindowLink{}, afterError(label, ErrLinkChanged)
	}

	return link.Handle(), nil
}

// Move moves this window link to another session s at the specified slot index.
// A nil Index chooses a free slot. Returns a handle for the confirmed destination slot.
func (l WindowLink) Move(ctx context.Context, s Session, opts LinkOptions) (WindowLink, error) {
	if err := l.check(); err != nil {
		return WindowLink{}, opError("WindowLink.Move", err)
	}

	target, err := linkTarget(s, opts.Index)
	if err != nil {
		return WindowLink{}, opError("WindowLink.Move", err)
	}

	if opts.Index == nil && opts.Replace {
		return WindowLink{}, opError(
			"WindowLink.Move",
			invalid("Replace requires an explicit index"),
		)
	}

	args := []string{"-s", l.target(), "-t", target}
	if !opts.Select {
		args = append(args, "-d")
	}

	if opts.Replace {
		args = append(args, "-k")
	}

	opCtx, op, err := beginHandles(ctx, &l.h, &s.h)
	if err != nil {
		return WindowLink{}, opError("WindowLink.Move", err)
	}
	defer op.close()

	return mutateLink(opCtx, "WindowLink.Move", op, l.h, l.guard(), "move-window", args, target)
}

// Swap exchanges the slot positions of this window link and another window link.
func (l WindowLink) Swap(ctx context.Context, other WindowLink, opts SwapWindowOptions) error {
	if err := l.check(); err != nil {
		return opError("WindowLink.Swap", err)
	}

	if err := other.check(); err != nil {
		return opError("WindowLink.Swap", err)
	}

	opCtx, op, err := beginHandles(ctx, &l.h, &other.h)
	if err != nil {
		return opError("WindowLink.Swap", err)
	}
	defer op.close()

	g := l.guard()
	g.links = append(g.links, other.guard().links...)

	args := []string{"-s", l.target(), "-t", other.target()}
	if !opts.Select {
		args = append(args, "-d")
	}

	_, err = l.h.server.execute(opCtx, op, emptyPlan(command("swap-window", args...)), g, nil)

	return opError("WindowLink.Swap", err)
}

// Join moves this pane from its current window into target's window as a split.
func (p Pane) Join(ctx context.Context, target Pane, opts JoinOptions) error {
	if opts.Direction > Horizontal {
		return opError("Pane.Join", invalid("direction"))
	}

	size, err := opts.Size.args()
	if err != nil {
		return opError("Pane.Join", err)
	}

	args := []string{"-s", p.h.id, "-t", target.h.id}
	if !opts.Select {
		args = append(args, "-d")
	}

	if opts.Before {
		args = append(args, "-b")
	}

	if opts.FullSize {
		args = append(args, "-f")
	}

	if opts.Direction == Horizontal {
		args = append(args, "-h")
	} else {
		args = append(args, "-v")
	}

	args = append(args, size...)

	opCtx, op, err := beginHandles(ctx, &p.h, &target.h)
	if err != nil {
		return opError("Pane.Join", err)
	}
	defer op.close()

	_, err = p.h.server.execute(
		opCtx,
		op,
		emptyPlan(command("join-pane", args...)),
		p.h.guard(),
		nil,
	)

	return opError("Pane.Join", err)
}

// Move is an alias for [Pane.Join], moving this pane beside target pane.
func (p Pane) Move(ctx context.Context, target Pane, opts JoinOptions) error {
	return p.Join(ctx, target, opts)
}

// Swap exchanges the positions and dimensions of this pane and another pane.
// Use [Pane.SwapUp] and [Pane.SwapDown] to swap with a neighbor.
func (p Pane) Swap(ctx context.Context, other Pane, opts SwapPaneOptions) error {
	opCtx, op, err := beginHandles(ctx, &p.h, &other.h)
	if err != nil {
		return opError("Pane.Swap", err)
	}
	defer op.close()

	args := []string{"-s", p.h.id, "-t", other.h.id}
	if !opts.Select {
		args = append(args, "-d")
	}

	_, err = p.h.server.execute(
		opCtx,
		op,
		emptyPlan(command("swap-pane", args...)),
		p.h.guard(),
		nil,
	)

	return opError("Pane.Swap", err)
}

// Break removes this pane from its current window and creates a new window containing only
// this pane in session s. Returns a [WindowLink] handle for the new window.
func (p Pane) Break(ctx context.Context, s Session, opts BreakOptions) (WindowLink, error) {
	target, err := linkTarget(s, opts.Index)
	if err != nil {
		return WindowLink{}, opError("Pane.Break", err)
	}

	// Unlike new-window, break-pane stores -n verbatim without format expansion.
	if !wire.ValidString(opts.Name) {
		return WindowLink{}, opError("Pane.Break", invalid("NUL literal"))
	}

	if err := windowName(opts.Name); err != nil {
		return WindowLink{}, opError("Pane.Break", err)
	}

	opCtx, op, err := beginHandles(ctx, &p.h, &s.h)
	if err != nil {
		return WindowLink{}, opError("Pane.Break", err)
	}
	defer op.close()

	args := breakArgs(p.h.id, target, opts)

	r, err := p.h.server.execute(
		opCtx,
		op,
		recordsPlan(command("break-pane", args...)),
		p.h.guard(),
		nil,
	)
	if err != nil {
		return WindowLink{}, opError("Pane.Break", err)
	}

	rows, err := parseRaw(r.Stdout, fieldsFor(ObjectKindWindow), "window")
	if err != nil || len(rows) != 1 {
		if err == nil {
			err = ErrProtocol
		}

		return WindowLink{}, afterError(
			"Pane.Break",
			err,
			recoverCreated(r.Stdout, ObjectKindWindow)...,
		)
	}

	_, link, err := p.h.server.decodeWindow(rows[0], &p.h.origin)
	if err != nil {
		return WindowLink{}, afterError(
			"Pane.Break",
			err,
			recoverCreated(r.Stdout, ObjectKindWindow)...,
		)
	}

	if err = opCtx.Err(); err != nil {
		return link.Handle(), afterError("Pane.Break", err, createdFromHandle(link.link.h))
	}

	return link.Handle(), nil
}

func breakArgs(paneID string, target string, opts BreakOptions) []string {
	args := []string{
		"-s",
		paneID,
		"-t",
		target,
		"-P",
		"-F",
		wire.RecordFormat(fieldsFor(ObjectKindWindow)),
	}
	if !opts.Select {
		args = append(args, "-d")
	}

	if opts.Name != "" {
		args = append(args, "-n", opts.Name)
	}

	return args
}

// Pipe deliberately starts a background shell command on the server and pipes pane I/O into it.
// To stop piping, callers must explicitly invoke [Pane.StopPipe].
func (p Pane) Pipe(ctx context.Context, script string, opts PipeOptions) error {
	if !wire.ValidString(script) || script == "" {
		return opError("Pane.Pipe", invalid("pipe script"))
	}

	args := []string{"-t", p.h.id}
	if opts.OnlyIfNotPiped {
		args = append(args, "-o")
	}

	if opts.Input {
		args = append(args, "-I")
	}

	if opts.Output {
		args = append(args, "-O")
	}

	args = append(args, "--", wire.LiteralTimeFormat(script))

	return p.h.act(ctx, "Pane.Pipe", "pipe-pane", args...)
}

// StopPipe stops any active background shell command piping I/O from this pane.
func (p Pane) StopPipe(ctx context.Context) error {
	return p.h.act(ctx, "Pane.StopPipe", "pipe-pane", "-t", p.h.id)
}

// NextWindow selects the next window in this session.
func (s Session) NextWindow(ctx context.Context) error {
	return s.h.act(ctx, "Session.NextWindow", "next-window", "-t", s.h.id)
}

// PreviousWindow selects the previous window in this session.
func (s Session) PreviousWindow(ctx context.Context) error {
	return s.h.act(ctx, "Session.PreviousWindow", "previous-window", "-t", s.h.id)
}

// SelectAdjacent selects a neighboring pane using tmux's directional navigation.
func (p Pane) SelectAdjacent(ctx context.Context, direction PaneDirection) error {
	var flag string

	switch direction {
	case PaneDirectionAbove:
		flag = "-U"
	case PaneDirectionBelow:
		flag = "-D"
	case PaneDirectionLeft:
		flag = "-L"
	case PaneDirectionRight:
		flag = "-R"
	default:
		return opError("Pane.SelectAdjacent", invalid("pane direction"))
	}

	return p.h.act(ctx, "Pane.SelectAdjacent", "select-pane", "-t", p.h.id, flag)
}

// The native link/move command claims this slot without -k. If another client
// claims it first, tmux rejects the mutation rather than overwriting that client.
func freeWindowIndex(
	ctx context.Context,
	label string,
	op *operation,
	server *Server,
	id ServerIdentity,
	target string,
) (int, error) {
	r, err := server.execute(
		ctx,
		op,
		recordsPlan(
			command(
				"display-message",
				"-p",
				"-t",
				target,
				wire.RecordFormat([]string{"base-index"}),
			),
		),
		newGuard(id),
		nil,
	)
	if err != nil {
		return 0, err
	}

	rows, err := wire.ParseRecords(r.Stdout, 1)
	if err != nil || len(rows) != 1 {
		return 0, ErrProtocol
	}

	index, err := strconv.Atoi(rows[0][0])
	if err != nil || index < 0 {
		return 0, ErrProtocol
	}

	_, links, err := server.windows(ctx, label, op, id, target)
	if err != nil {
		return 0, err
	}

	used := make(map[int]bool, len(links))
	for _, link := range links {
		used[link.Index] = true
	}

	for used[index] {
		index++
	}

	if index > 1<<30 {
		return 0, invalid("index")
	}

	return index, nil
}
