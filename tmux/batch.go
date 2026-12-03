package tmux

import (
	"context"
	"slices"
	"strings"

	"github.com/zigai/gotmux/internal/wire"
)

// Batch collects typed mutations for one [Server] and executes them in order in a single
// tmux command list (one subprocess, or one control-mode request). When any added handle
// carries a verified daemon, client, or window-link identity (or [Batch.GuardServer] is
// called), [Batch.Run] guards the entire batch against server restart or target reuse
// before running the first command.
//
// tmux executes commands sequentially without transactional rollback: if command N fails,
// commands 0 through N-1 remain in effect.
type Batch struct {
	server *Server
	nodes  []wireNode
	guard  *guard
	err    error
}

// Batch returns a new empty [Batch] targeting this server.
func (s *Server) Batch() *Batch {
	return &Batch{server: s, nodes: nil, guard: nil, err: nil}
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

	b.mergeGuard(newGuard(id))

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

// SetServerUserOption queues setting a server-scoped @user option (set-option -s).
func (b *Batch) SetServerUserOption(name string, value string) *Batch {
	return b.setUserOption("-s", name, value)
}

// UnsetServerUserOption queues unsetting a server-scoped @user option (set-option -s -u).
func (b *Batch) UnsetServerUserOption(name string) *Batch {
	return b.unsetUserOption("-s", name)
}

// SetGlobalSessionUserOption queues setting a global session @user option (set-option -g).
func (b *Batch) SetGlobalSessionUserOption(name string, value string) *Batch {
	return b.setUserOption("-g", name, value)
}

// UnsetGlobalSessionUserOption queues unsetting a global session @user option (set-option -g -u).
func (b *Batch) UnsetGlobalSessionUserOption(name string) *Batch {
	return b.unsetUserOption("-g", name)
}

// Run executes all queued mutations in a single tmux round trip.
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

	p := plan{nodes: slices.Clone(b.nodes), mode: replyEmpty, allowStart: false}
	_, err = b.server.execute(opCtx, op, p, b.guard, nil)

	return opError(label, err)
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

	if err := h.check(); err != nil {
		b.fail(err)

		return false
	}

	if h.server.endpoint != b.server.endpoint ||
		(h.server.lifetime != nil && b.server.lifetime != nil && h.server.lifetime != b.server.lifetime) {
		b.fail(ErrInvalidHandle)

		return false
	}

	if b.server.conn != nil && h.origin.valid() && h.origin.Generation != b.server.conn.generation {
		b.fail(ErrInvalidHandle)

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
			identity: g.identity,
			links:    slices.Clone(g.links),
			clients:  slices.Clone(g.clients),
		}

		return
	}

	if !b.guard.identity.sameDaemon(g.identity) {
		b.fail(ErrInvalidHandle)

		return
	}

	for _, c := range g.clients {
		if !slices.Contains(b.guard.clients, c) {
			b.guard.clients = append(b.guard.clients, c)
		}
	}

	for _, l := range g.links {
		if !slices.Contains(b.guard.links, l) {
			b.guard.links = append(b.guard.links, l)
		}
	}
}

func (b *Batch) setUserOption(scopeFlag string, name string, value string) *Batch {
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

	b.nodes = append(b.nodes, leaf(command("set-option", scopeFlag, "--", name, value)))

	return b
}

func (b *Batch) unsetUserOption(scopeFlag string, name string) *Batch {
	if !b.ready() {
		return b
	}

	if !scalarUserOptionName(name) {
		b.fail(invalid("user option name"))

		return b
	}

	b.nodes = append(b.nodes, leaf(command("set-option", scopeFlag, "-u", "--", name)))

	return b
}

func scalarUserOptionName(name string) bool {
	return !strings.HasSuffix(name, "]") && userOptionName(name)
}
