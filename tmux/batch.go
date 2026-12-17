package tmux

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"github.com/zigai/gotmux/internal/wire"
)

// Batch collects typed mutations for one [Server] and executes them in order in a single
// tmux command list (one subprocess, or one control-mode request), or in several when one
// would exceed tmux's 16 KiB client message limit. When any added handle carries a verified
// daemon, client, pane, or window-link identity (or [Batch.GuardServer], [Batch.GuardPane],
// or [Batch.GuardClientWritable] is called), [Batch.Run] guards every command list against
// server restart or target reuse before running its first command.
//
// tmux executes commands sequentially without transactional rollback: if command N fails,
// commands 0 through N-1 remain in effect.
type Batch struct {
	server         *Server
	nodes          []wireNode
	guard          *guard
	input          []byte
	hasWriteBuffer bool
	writeBufferIdx int
	err            error
}

// Batch returns a new empty [Batch] targeting this server.
func (s *Server) Batch() *Batch {
	return &Batch{
		server:         s,
		nodes:          nil,
		guard:          nil,
		input:          nil,
		hasWriteBuffer: false,
		writeBufferIdx: 0,
		err:            nil,
	}
}

// Len returns the number of commands queued in the batch.
func (b *Batch) Len() int {
	if b == nil {
		return 0
	}

	return len(b.nodes)
}

// GuardServer fences the batch against daemon restart using a verified [ServerIdentity].
func (b *Batch) GuardServer(id ServerIdentity) *Batch {
	if !b.ready() {
		return b
	}

	if !id.valid() || id.Endpoint != b.server.endpoint {
		b.fail(ErrInvalidHandle)

		return b
	}

	if b.server.conn != nil && id.Generation != b.server.conn.generation {
		b.fail(ErrInvalidHandle)

		return b
	}

	if err := b.server.validateBoundIdentity(id); err != nil {
		b.fail(err)

		return b
	}

	b.mergeGuard(newGuard(id))

	return b
}

// GuardPane fences the batch against the target pane disappearing or changing incarnation
// (window, session, PID, TTY, or dead state). Returns [ErrPaneChanged] before executing
// any queued command if the pane no longer matches info.
func (b *Batch) GuardPane(info PaneInfo) *Batch {
	if !b.addHandle(info.h) {
		return b
	}

	if !info.ID.Valid() || !info.WindowID.Valid() {
		b.fail(ErrInvalidHandle)

		return b
	}

	sid, _ := info.SessionID.Get()
	check := paneCheck{
		id:        info.ID,
		windowID:  info.WindowID,
		sessionID: sid,
		pid:       info.PID,
		tty:       info.TTY,
		dead:      info.Dead,
	}

	g := info.h.guard()
	if g == nil {
		g = versionGuard()
	}

	g.panes = append(g.panes, check)
	b.mergeGuard(g)

	return b
}

// GuardClientWritable fences the batch against the target client disconnecting, changing
// identity, becoming read-only, or leaving its observed session. Returns [ErrClientChanged]
// before executing any queued command if the client no longer matches.
func (b *Batch) GuardClientWritable(info ClientInfo) *Batch {
	if !b.addHandle(info.h) {
		return b
	}

	if !info.Name.Valid() || info.PID <= 0 || info.Created.IsZero() {
		b.fail(ErrInvalidHandle)

		return b
	}

	sid, _ := info.SessionID.Get()
	check := clientCheck{
		name:            info.Name,
		pid:             info.PID,
		created:         info.Created.Unix(),
		requireWritable: true,
		allowControl:    info.Control,
		sessionID:       sid,
	}

	g := info.h.guard()
	if g == nil {
		g = versionGuard()
	}

	g.clients = []clientCheck{check}
	b.mergeGuard(g)

	return b
}

// ClosePopup queues closing any active popup on client (display-popup -C).
func (b *Batch) ClosePopup(client Client) *Batch {
	if !b.addHandle(client.h) {
		return b
	}

	b.nodes = append(b.nodes, leaf(command("display-popup", "-C", "-c", client.h.id)))

	return b
}

// SwitchClient queues switching client to display session (switch-client).
func (b *Batch) SwitchClient(client Client, session Session, opts SwitchOptions) *Batch {
	if !b.addHandle(client.h) || !b.addHandle(session.h) {
		return b
	}

	args := []string{"-c", client.h.id, "-t", session.h.id}
	if opts.ToggleReadOnly {
		args = append(args, "-r")
	}

	if opts.PreserveEnvironment {
		args = append(args, "-E")
	}

	b.nodes = append(b.nodes, leaf(command("switch-client", args...)))

	return b
}

// SwitchClientKeyTable queues switching client to key table (switch-client -T).
func (b *Batch) SwitchClientKeyTable(client Client, table KeyTable) *Batch {
	if !b.addHandle(client.h) {
		return b
	}

	if !table.Valid() {
		b.fail(invalid("key table"))

		return b
	}

	b.nodes = append(
		b.nodes,
		leaf(command("switch-client", "-c", client.h.id, "-T", string(table))),
	)

	return b
}

// SendClientKey queues sending a key as if typed by client (send-keys -K -c).
func (b *Batch) SendClientKey(client Client, key Key) *Batch {
	if !b.addHandle(client.h) {
		return b
	}

	if !key.Valid() {
		b.fail(invalid("key"))

		return b
	}

	b.nodes = append(
		b.nodes,
		leaf(command("send-keys", "-K", "-c", client.h.id, "--", string(key))),
	)

	return b
}

// SelectWindow queues selecting window as the active window (select-window).
func (b *Batch) SelectWindow(window Window, opts SelectWindowOptions) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	args := []string{"-t", window.h.id}
	if opts.PreserveZoom {
		args = append(args, "-Z")
	}

	if opts.Last {
		args = append(args, "-l")
	}

	b.nodes = append(b.nodes, leaf(command("select-window", args...)))

	return b
}

// SelectPane queues selecting pane as the active pane (select-pane).
func (b *Batch) SelectPane(pane Pane, opts SelectPaneOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	args := []string{"-t", pane.h.id}
	if opts.PreserveZoom {
		args = append(args, "-Z")
	}

	if opts.Last {
		args = append(args, "-l")
	}

	b.nodes = append(b.nodes, leaf(command("select-pane", args...)))

	return b
}

// SetPaneTitle queues updating pane's title string (select-pane -T).
func (b *Batch) SetPaneTitle(pane Pane, title string) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	v, err := literal(title)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("select-pane", "-t", pane.h.id, "-T", v)))

	return b
}

// RenameWindow queues renaming window (rename-window).
func (b *Batch) RenameWindow(window Window, name string) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	if err := windowName(name); err != nil {
		b.fail(err)

		return b
	}

	v, err := literal(name)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("rename-window", "-t", window.h.id, "--", v)))

	return b
}

// RenameSession queues renaming session (rename-session).
func (b *Batch) RenameSession(session Session, name string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	if err := sessionName(name, false); err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(
		b.nodes,
		leaf(command("rename-session", "-t", session.h.id, "--", wire.LiteralFormat(name))),
	)

	return b
}

// KillPane queues terminating pane (kill-pane).
func (b *Batch) KillPane(pane Pane) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	b.nodes = append(b.nodes, leaf(command("kill-pane", "-t", pane.h.id)))

	return b
}

// KillWindow queues destroying window across all sessions where it is linked (kill-window).
func (b *Batch) KillWindow(window Window) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	b.nodes = append(b.nodes, leaf(command("kill-window", "-t", window.h.id)))

	return b
}

// KillSession queues terminating session (kill-session).
func (b *Batch) KillSession(session Session) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	b.nodes = append(b.nodes, leaf(command("kill-session", "-t", session.h.id)))

	return b
}

// ResizeWindow queues resizing window (resize-window).
func (b *Batch) ResizeWindow(window Window, size Size) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	args, err := resizeArgs(window.h.id, size)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("resize-window", args...)))

	return b
}

// ResizePane queues resizing pane (resize-pane).
func (b *Batch) ResizePane(pane Pane, size Size) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	args, err := resizeArgs(pane.h.id, size)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("resize-pane", args...)))

	return b
}

// SelectLayout queues applying a named or serialized layout to window (select-layout).
func (b *Batch) SelectLayout(window Window, layout Layout) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	if layout == "" || !wire.ValidString(string(layout)) {
		b.fail(invalid("layout"))

		return b
	}

	b.nodes = append(
		b.nodes,
		leaf(command("select-layout", "-t", window.h.id, "--", string(layout))),
	)

	return b
}

// RespawnPane queues re-executing a command in pane (respawn-pane).
func (b *Batch) RespawnPane(pane Pane, opts RespawnOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	opts.Dir = b.server.resolvePath(opts.Dir)

	args, err := respawnArgs(pane.h.id, opts)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("respawn-pane", args...)))

	return b
}

// SendKeys queues sending key symbols into pane (send-keys).
func (b *Batch) SendKeys(pane Pane, opts SendKeysOptions, keys ...Key) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	flagArgs, err := sendKeysFlagArgs(opts)
	if err != nil {
		b.fail(err)

		return b
	}

	if len(keys) == 0 && !opts.Reset && !opts.MouseForward {
		return b
	}

	args := append([]string{"-t", pane.h.id}, flagArgs...)

	if len(keys) > 0 {
		if err := validateKeyList(keys, opts.Hex); err != nil {
			b.fail(err)

			return b
		}

		args = append(args, "--")
		for _, k := range keys {
			args = append(args, string(k))
		}
	}

	b.nodes = append(b.nodes, leaf(command("send-keys", args...)))

	return b
}

// SendText queues sending literal text into pane (send-keys -l unless Hex or ExpandFormat is set).
func (b *Batch) SendText(pane Pane, text string, opts SendKeysOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	if !wire.ValidString(text) {
		b.fail(invalid("text contains NUL; use a binary buffer"))

		return b
	}

	flagArgs, err := sendKeysFlagArgs(opts)
	if err != nil {
		b.fail(err)

		return b
	}

	if text == "" && !opts.Reset && !opts.MouseForward {
		return b
	}

	textArgs, err := sendTextArgs(text, opts.Hex)
	if err != nil {
		b.fail(err)

		return b
	}

	args := append([]string{"-t", pane.h.id}, flagArgs...)
	if !opts.Hex && !opts.ExpandFormat {
		args = append(args, "-l")
	}

	args = append(args, textArgs...)
	b.nodes = append(b.nodes, leaf(command("send-keys", args...)))

	return b
}

// WriteBuffer queues loading binary data into buf via stdin (load-buffer -- -).
// At most one WriteBuffer may be queued per batch; requires subprocess transport.
func (b *Batch) WriteBuffer(buf BufferRef, data []byte) *Batch {
	if !b.ready() {
		return b
	}

	if b.server.conn != nil {
		b.fail(unsupportedControl("stdin transport", ErrTransportUnsupported))

		return b
	}

	if len(data) == 0 {
		b.fail(unsupported("zero-length buffer replacement is not representable in stock tmux"))

		return b
	}

	if int64(len(data)) > b.server.config.Limits.InputBytes {
		b.fail(ErrInputLimit)

		return b
	}

	if b.hasWriteBuffer {
		b.fail(invalid("at most one WriteBuffer per batch"))

		return b
	}

	args, err := buf.args()
	if err != nil {
		b.fail(err)

		return b
	}

	args = append(args, "--", "-")
	b.input = bytes.Clone(data)
	b.hasWriteBuffer = true
	b.writeBufferIdx = len(b.nodes)
	b.nodes = append(b.nodes, leaf(command("load-buffer", args...)))

	return b
}

// PasteBuffer queues pasting buf into pane (paste-buffer).
func (b *Batch) PasteBuffer(pane Pane, buf BufferRef, opts PasteOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	args, err := buf.args()
	if err != nil {
		b.fail(err)

		return b
	}

	flags, err := pasteFlags(opts)
	if err != nil {
		b.fail(err)

		return b
	}

	args = append(args, "-t", pane.h.id)
	args = append(args, flags...)
	b.nodes = append(b.nodes, leaf(command("paste-buffer", args...)))

	return b
}

// DeleteBuffer queues removing buf from the server's buffer stack (delete-buffer).
func (b *Batch) DeleteBuffer(buf BufferRef) *Batch {
	if !b.ready() {
		return b
	}

	args, err := buf.args()
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("delete-buffer", args...)))

	return b
}

// SetServerOption queues setting a server-scoped option (set-option -s).
func (b *Batch) SetServerOption(name string, opts SetOptionOptions) *Batch {
	return b.setOption([]string{"-s"}, name, opts)
}

// UnsetServerOption queues unsetting a server-scoped option (set-option -s -u).
func (b *Batch) UnsetServerOption(name string, opts UnsetOptionOptions) *Batch {
	return b.unsetOption([]string{"-s"}, name, opts)
}

// SetServerUserOption queues setting a server-scoped @user option (set-option -s).
func (b *Batch) SetServerUserOption(name string, value string) *Batch {
	return b.setUserOption([]string{"-s"}, name, value)
}

// UnsetServerUserOption queues unsetting a server-scoped @user option (set-option -s -u).
func (b *Batch) UnsetServerUserOption(name string) *Batch {
	return b.unsetUserOption([]string{"-s"}, name)
}

// SetGlobalSessionOption queues setting a global session option (set-option -g).
func (b *Batch) SetGlobalSessionOption(name string, opts SetOptionOptions) *Batch {
	return b.setOption([]string{"-g"}, name, opts)
}

// UnsetGlobalSessionOption queues unsetting a global session option (set-option -g -u).
func (b *Batch) UnsetGlobalSessionOption(name string, opts UnsetOptionOptions) *Batch {
	return b.unsetOption([]string{"-g"}, name, opts)
}

// SetGlobalSessionUserOption queues setting a global session @user option (set-option -g).
func (b *Batch) SetGlobalSessionUserOption(name string, value string) *Batch {
	return b.setUserOption([]string{"-g"}, name, value)
}

// UnsetGlobalSessionUserOption queues unsetting a global session @user option (set-option -g -u).
func (b *Batch) UnsetGlobalSessionUserOption(name string) *Batch {
	return b.unsetUserOption([]string{"-g"}, name)
}

// SetGlobalWindowOption queues setting a global window option (set-option -g -w).
func (b *Batch) SetGlobalWindowOption(name string, opts SetOptionOptions) *Batch {
	return b.setOption([]string{"-g", "-w"}, name, opts)
}

// UnsetGlobalWindowOption queues unsetting a global window option (set-option -g -w -u).
func (b *Batch) UnsetGlobalWindowOption(name string, opts UnsetOptionOptions) *Batch {
	return b.unsetOption([]string{"-g", "-w"}, name, opts)
}

// SetGlobalWindowUserOption queues setting a global window @user option (set-option -g -w).
func (b *Batch) SetGlobalWindowUserOption(name string, value string) *Batch {
	return b.setUserOption([]string{"-g", "-w"}, name, value)
}

// UnsetGlobalWindowUserOption queues unsetting a global window @user option (set-option -g -w -u).
func (b *Batch) UnsetGlobalWindowUserOption(name string) *Batch {
	return b.unsetUserOption([]string{"-g", "-w"}, name)
}

// SetSessionOption queues setting a session-scoped option (set-option -t).
func (b *Batch) SetSessionOption(session Session, name string, opts SetOptionOptions) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.setOption([]string{"-t", session.h.id}, name, opts)
}

// UnsetSessionOption queues unsetting a session-scoped option (set-option -t -u).
func (b *Batch) UnsetSessionOption(session Session, name string, opts UnsetOptionOptions) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.unsetOption([]string{"-t", session.h.id}, name, opts)
}

// SetSessionUserOption queues setting a session-scoped @user option (set-option -t).
func (b *Batch) SetSessionUserOption(session Session, name string, value string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.setUserOption([]string{"-t", session.h.id}, name, value)
}

// UnsetSessionUserOption queues unsetting a session-scoped @user option (set-option -t -u).
func (b *Batch) UnsetSessionUserOption(session Session, name string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.unsetUserOption([]string{"-t", session.h.id}, name)
}

// SetWindowOption queues setting a window-scoped option (set-option -w -t).
func (b *Batch) SetWindowOption(window Window, name string, opts SetOptionOptions) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	return b.setOption([]string{"-w", "-t", window.h.id}, name, opts)
}

// UnsetWindowOption queues unsetting a window-scoped option (set-option -w -t -u).
func (b *Batch) UnsetWindowOption(window Window, name string, opts UnsetOptionOptions) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	return b.unsetOption([]string{"-w", "-t", window.h.id}, name, opts)
}

// SetWindowUserOption queues setting a window-scoped @user option (set-option -w -t).
func (b *Batch) SetWindowUserOption(window Window, name string, value string) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	return b.setUserOption([]string{"-w", "-t", window.h.id}, name, value)
}

// UnsetWindowUserOption queues unsetting a window-scoped @user option (set-option -w -t -u).
func (b *Batch) UnsetWindowUserOption(window Window, name string) *Batch {
	if !b.addHandle(window.h) {
		return b
	}

	return b.unsetUserOption([]string{"-w", "-t", window.h.id}, name)
}

// SetPaneOption queues setting a pane-scoped option (set-option -p -t).
func (b *Batch) SetPaneOption(pane Pane, name string, opts SetOptionOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	return b.setOption([]string{"-p", "-t", pane.h.id}, name, opts)
}

// UnsetPaneOption queues unsetting a pane-scoped option (set-option -p -t -u).
func (b *Batch) UnsetPaneOption(pane Pane, name string, opts UnsetOptionOptions) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	return b.unsetOption([]string{"-p", "-t", pane.h.id}, name, opts)
}

// SetPaneUserOption queues setting a pane-scoped @user option (set-option -p -t).
func (b *Batch) SetPaneUserOption(pane Pane, name string, value string) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	return b.setUserOption([]string{"-p", "-t", pane.h.id}, name, value)
}

// UnsetPaneUserOption queues unsetting a pane-scoped @user option (set-option -p -t -u).
func (b *Batch) UnsetPaneUserOption(pane Pane, name string) *Batch {
	if !b.addHandle(pane.h) {
		return b
	}

	return b.unsetUserOption([]string{"-p", "-t", pane.h.id}, name)
}

// SetServerEnvironment queues setting a global server environment variable (set-environment -g).
func (b *Batch) SetServerEnvironment(name string, value string) *Batch {
	return b.changeEnv([]string{"-g"}, name, value, "")
}

// SetServerHiddenEnvironment queues setting a hidden global environment variable (set-environment -g -h).
func (b *Batch) SetServerHiddenEnvironment(name string, value string) *Batch {
	return b.changeEnv([]string{"-g"}, name, value, "-h")
}

// UnsetServerEnvironment queues unsetting a global environment variable (set-environment -g -u).
func (b *Batch) UnsetServerEnvironment(name string) *Batch {
	return b.changeEnv([]string{"-g"}, name, "", "-u")
}

// RemoveServerEnvironment queues marking a global environment variable for removal (set-environment -g -r).
func (b *Batch) RemoveServerEnvironment(name string) *Batch {
	return b.changeEnv([]string{"-g"}, name, "", "-r")
}

// SetSessionEnvironment queues setting a session environment variable (set-environment -t).
func (b *Batch) SetSessionEnvironment(session Session, name string, value string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.changeEnv([]string{"-t", session.h.id}, name, value, "")
}

// SetSessionHiddenEnvironment queues setting a hidden session environment variable (set-environment -t -h).
func (b *Batch) SetSessionHiddenEnvironment(session Session, name string, value string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.changeEnv([]string{"-t", session.h.id}, name, value, "-h")
}

// UnsetSessionEnvironment queues unsetting a session environment variable (set-environment -t -u).
func (b *Batch) UnsetSessionEnvironment(session Session, name string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.changeEnv([]string{"-t", session.h.id}, name, "", "-u")
}

// RemoveSessionEnvironment queues marking a session environment variable for removal (set-environment -t -r).
func (b *Batch) RemoveSessionEnvironment(session Session, name string) *Batch {
	if !b.addHandle(session.h) {
		return b
	}

	return b.changeEnv([]string{"-t", session.h.id}, name, "", "-r")
}

// SetHook queues installing commands at index of the named hook in scope (set-hook).
func (b *Batch) SetHook(scope HookScope, name string, index int, commands CommandSequence) *Batch {
	if !b.addHookScope(scope) {
		return b
	}

	node, err := scope.setNode(name, index, commands)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, node)

	return b
}

// UnsetHook queues removing index of the named hook in scope (set-hook -u).
func (b *Batch) UnsetHook(scope HookScope, name string, index int) *Batch {
	if !b.addHookScope(scope) {
		return b
	}

	node, err := scope.unsetNode(name, index)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, node)

	return b
}

func (b *Batch) addHookScope(scope HookScope) bool {
	if scope.target.h.server != nil {
		return b.addHandle(scope.target.h)
	}

	if !b.ready() {
		return false
	}

	if scope.target.server == nil || scope.target.server.endpoint != b.server.endpoint {
		b.fail(ErrInvalidHandle)

		return false
	}

	return true
}

// Run executes all queued mutations in order, in as few tmux command lists as tmux's
// 16 KiB client message limit allows. Every command list carries the batch's guards; a
// batch that needs more than one is also pinned to the daemon that answers first.
//
// tmux stops a command list at its first failure, and command lists that already ran
// keep their effects. A failure's [Outcome] reports each queued command in Steps.
func (b *Batch) Run(ctx context.Context) error {
	const label = "Batch.Run"

	if b == nil || b.server == nil || b.server.runner == nil {
		return opError(label, ErrInvalidHandle)
	}

	if b.err != nil {
		return opError(label, b.err)
	}

	opCtx, op, err := b.server.begin(ctx)
	if err != nil {
		return opError(label, err)
	}
	defer op.close()

	if len(b.nodes) == 0 {
		return nil
	}

	parts, err := b.parts(opCtx, op)
	if err != nil {
		return opError(label, err)
	}

	steps := make([]StepOutcome, len(b.nodes))
	for i := range steps {
		steps[i] = StepOutcome{Index: i, Effect: EffectNotSent}
	}

	for _, part := range parts {
		p := plan{nodes: slices.Clone(part.nodes), mode: replyEmpty, allowStart: false}
		if _, err := b.server.execute(opCtx, op, p, part.guard, part.input); err != nil {
			return batchError(label, err, part, steps)
		}

		for i := range part.nodes {
			steps[part.start+i].Effect = EffectConfirmed
		}
	}

	return nil
}

type batchPart struct {
	start int
	nodes []wireNode
	guard *guard
	input []byte
}

func (b *Batch) parts(ctx context.Context, op *operation) ([]batchPart, error) {
	if !b.hasWriteBuffer || b.writeBufferIdx == len(b.nodes)-1 {
		return b.chunk(
			ctx,
			op,
			[]batchPart{{start: 0, nodes: b.nodes, guard: b.guard, input: b.input}},
		)
	}

	step1Guard, step2Guard, err := b.splitWriteBufferGuards(ctx, op)
	if err != nil {
		return nil, err
	}

	split := b.writeBufferIdx + 1

	return b.chunk(ctx, op, []batchPart{
		{start: 0, nodes: b.nodes[:split], guard: step1Guard, input: b.input},
		{start: split, nodes: b.nodes[split:], guard: step2Guard, input: nil},
	})
}

func (b *Batch) chunk(ctx context.Context, op *operation, phases []batchPart) ([]batchPart, error) {
	if b.server.conn != nil {
		return phases, nil
	}

	parts, err := chunkPhases(b.server, phases)
	if err != nil {
		return nil, err
	}

	if len(parts) == 1 {
		return parts, nil
	}

	if !guardsIdentity(parts) {
		info, err := b.server.verifiedInfo(ctx, op)
		if err != nil {
			return nil, err
		}

		for i := range phases {
			phases[i].guard = withIdentity(b.server.effectiveGuard(phases[i].guard), info.Identity)
		}

		if parts, err = chunkPhases(b.server, phases); err != nil {
			return nil, err
		}
	}

	return parts, checkPartsInput(op, parts)
}

func chunkPhases(s *Server, phases []batchPart) ([]batchPart, error) {
	var parts []batchPart

	for _, phase := range phases {
		g := s.effectiveGuard(phase.guard)

		chunks, err := chunkWireNodes(g, phase.nodes)
		if err != nil {
			return nil, err
		}

		start := phase.start
		for i, nodes := range chunks {
			part := batchPart{start: start, nodes: nodes, guard: g, input: nil}
			if i == len(chunks)-1 {
				part.input = phase.input
			}

			parts = append(parts, part)
			start += len(nodes)
		}
	}

	return parts, nil
}

func guardsIdentity(parts []batchPart) bool {
	for _, part := range parts {
		if part.guard == nil || part.guard.versionOnly {
			return false
		}
	}

	return true
}

func withIdentity(g *guard, id ServerIdentity) *guard {
	if g == nil {
		return newGuard(id)
	}

	if !g.versionOnly {
		return g
	}

	return &guard{
		identity:    id,
		versionOnly: false,
		links:       slices.Clone(g.links),
		clients:     slices.Clone(g.clients),
		panes:       slices.Clone(g.panes),
	}
}

func checkPartsInput(op *operation, parts []batchPart) error {
	total := int64(0)

	for _, part := range parts {
		size, err := commandSize(part.guard, part.nodes)
		if err != nil {
			return err
		}

		total += int64(size.bytes) + int64(len(part.input))
	}

	if total > op.input {
		return ErrInputLimit
	}

	return nil
}

func batchError(label string, err error, part batchPart, steps []StepOutcome) error {
	outcome := outcomeOf(err)
	for i := range part.nodes {
		steps[part.start+i].Effect = outcome.Effect
	}

	aggregate := outcome.Effect
	if part.start > 0 && aggregate == EffectNotSent {
		aggregate = EffectUnknown
	}

	return &OperationError{
		Operation: label,
		Outcome:   Outcome{Effect: aggregate, Steps: steps, Created: nil},
		Err:       err,
	}
}

func (b *Batch) splitWriteBufferGuards(
	ctx context.Context,
	op *operation,
) (*guard, *guard, error) {
	if b.guard != nil && !b.guard.versionOnly {
		return b.guard, newGuard(b.guard.identity), nil
	}

	if b.server.bound != nil && b.server.bound.valid() {
		return b.guard, newGuard(*b.server.bound), nil
	}

	info, err := b.server.verifiedInfo(ctx, op)
	if err != nil {
		return nil, nil, err
	}

	g := newGuard(info.Identity)

	return g, g, nil
}

func (b *Batch) ready() bool {
	if b == nil {
		return false
	}

	if b.err != nil {
		return false
	}

	if b.server == nil || b.server.runner == nil {
		b.err = ErrInvalidHandle

		return false
	}

	return true
}

func (b *Batch) fail(err error) {
	if b != nil && b.err == nil {
		b.err = err
	}
}

func (b *Batch) addHandle(h handle) bool {
	if !b.ready() {
		return false
	}

	if err := b.server.validateHandle(h); err != nil {
		b.fail(err)

		return false
	}

	b.mergeGuard(h.guard())

	return b.err == nil
}

func (b *Batch) mergeGuard(g *guard) {
	if g == nil {
		return
	}

	if b.guard == nil {
		b.guard = &guard{
			identity:    g.identity,
			versionOnly: g.versionOnly,
			links:       slices.Clone(g.links),
			clients:     slices.Clone(g.clients),
			panes:       slices.Clone(g.panes),
		}

		return
	}

	if !g.versionOnly {
		if b.guard.versionOnly {
			b.guard.identity = g.identity
			b.guard.versionOnly = false
		} else if !b.guard.identity.sameDaemon(g.identity) {
			b.fail(ErrInvalidHandle)

			return
		}
	}

	b.mergeClients(g.clients)
	b.mergeLinks(g.links)
	b.mergePanes(g.panes)
}

func (b *Batch) mergeClients(clients []clientCheck) {
	for _, c := range clients {
		b.mergeOneClient(c)
	}
}

func (b *Batch) mergeOneClient(c clientCheck) {
	for i, existing := range b.guard.clients {
		if existing == c {
			return
		}

		if existing.name != c.name || existing.pid != c.pid || existing.created != c.created {
			continue
		}

		if !existing.requireWritable && c.requireWritable {
			b.guard.clients[i] = c

			return
		}

		if existing.requireWritable && !c.requireWritable {
			return
		}
	}

	b.guard.clients = append(b.guard.clients, c)
}

func (b *Batch) mergeLinks(links []linkCheck) {
	for _, l := range links {
		if !slices.Contains(b.guard.links, l) {
			b.guard.links = append(b.guard.links, l)
		}
	}
}

func (b *Batch) mergePanes(panes []paneCheck) {
	for _, p := range panes {
		if !slices.Contains(b.guard.panes, p) {
			b.guard.panes = append(b.guard.panes, p)
		}
	}
}

func (b *Batch) setOption(scopeArgs []string, name string, opts SetOptionOptions) *Batch {
	if !b.ready() {
		return b
	}

	args, err := setOptionArgs(scopeArgs, name, opts)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("set-option", args...)))

	return b
}

func (b *Batch) unsetOption(scopeArgs []string, name string, opts UnsetOptionOptions) *Batch {
	if !b.ready() {
		return b
	}

	args, err := unsetOptionArgs(scopeArgs, name, opts)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("set-option", args...)))

	return b
}

func (b *Batch) setUserOption(scopeArgs []string, name string, value string) *Batch {
	if !b.ready() {
		return b
	}

	if !scalarUserOptionName(name) {
		b.fail(invalid("user option name"))

		return b
	}

	if !wire.ValidString(value) {
		b.fail(invalid("option value"))

		return b
	}

	args := append(append([]string{}, scopeArgs...), "--", name, value)
	b.nodes = append(b.nodes, leaf(command("set-option", args...)))

	return b
}

func (b *Batch) unsetUserOption(scopeArgs []string, name string) *Batch {
	if !b.ready() {
		return b
	}

	if !scalarUserOptionName(name) {
		b.fail(invalid("user option name"))

		return b
	}

	args := append(append([]string{}, scopeArgs...), "-u", "--", name)
	b.nodes = append(b.nodes, leaf(command("set-option", args...)))

	return b
}

func (b *Batch) changeEnv(scopeArgs []string, name string, value string, flag string) *Batch {
	if !b.ready() {
		return b
	}

	args, err := setEnvironmentArgs(scopeArgs, name, value, flag)
	if err != nil {
		b.fail(err)

		return b
	}

	b.nodes = append(b.nodes, leaf(command("set-environment", args...)))

	return b
}

func scalarUserOptionName(name string) bool {
	return !strings.HasSuffix(name, "]") && userOptionName(name)
}
