package tmux

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"

	"github.com/zigai/gotmux/internal/wire"
)

const (
	// KeyTablePrefix is the standard key table active after pressing the prefix key (default C-b).
	KeyTablePrefix KeyTable = "prefix"

	// KeyTableCopyMode is the key table active when emacs-style copy mode is entered.
	KeyTableCopyMode KeyTable = "copy-mode"

	// KeyTableCopyModeVi is the key table active when vi-style copy mode is entered.
	KeyTableCopyModeVi KeyTable = "copy-mode-vi"

	listKeysTemplate = "#{?notes_only," +
		"#{key_prefix} " +
		"#{p|#{key_string_width}:key_string} " +
		"#{?key_note,#{key_note},#{key_command}}" +
		"," +
		"bind-key #{?key_has_repeat,#{?key_repeat,-r,  },} " +
		"-T #{p|#{key_table_width}:key_table} " +
		"#{p|#{key_string_width}:#{q|a:key_string}} " +
		"#{key_command}}"
)

type (
	// KeyTable identifies a named tmux key binding table (such as "prefix" or "root").
	KeyTable string

	// BindOptions configures key binding registration and modification.
	//
	//exhaustruct:optional
	BindOptions struct {
		// Repeat allows the bound key to be pressed multiple times without re-entering prefix (-r flag).
		Repeat bool

		// Note is an optional descriptive note for this key binding displayed in list-keys (-N flag).
		Note string

		// ClearNote clears any existing note attached to this key binding (-N "" flag).
		ClearNote bool
	}

	// UnbindOptions configures key binding removal behavior.
	//
	//exhaustruct:optional
	UnbindOptions struct {
		// All removes all key bindings in the specified table (-a flag).
		// When All is true, key may be empty ("").
		All bool

		// Quiet prevents errors from being returned if the key is not bound (-q flag).
		Quiet bool
	}

	// BindingsOptions configures key binding listing and filtering queries.
	//
	//exhaustruct:optional
	BindingsOptions struct {
		// Table optionally restricts listing to a specific key table (-T flag).
		// If Table is empty, all key tables are listed.
		Table KeyTable

		// Key optionally restricts listing to a specific key combination.
		Key Key

		// FirstMatch limits output to the first matching key binding (-1 flag).
		FirstMatch bool

		// NotesOnly queries bindings with attached notes (-N flag).
		NotesOnly bool

		// Prefix specifies a prefix string printed before each key in notes view (-P flag).
		Prefix string
	}

	// BindingNote captures a key binding and its note from list-keys -N.
	BindingNote struct {
		// Raw is the exact output line from list-keys -N.
		Raw string

		// Key is the key combination string as reported in notes view (e.g. "C-b Tab", "MYPREFIX Tab").
		Key string

		// Note is the descriptive note text attached to the key.
		Note string
	}

	// BindingInfo captures a point-in-time snapshot of a registered key binding.
	BindingInfo struct {
		// Table is the key table where the binding is registered.
		Table KeyTable

		// Key is the key combination triggering this binding.
		Key Key

		// Repeat indicates whether this key can repeat without re-entering the prefix.
		Repeat bool

		// Payload is the command sequence executed when this key is pressed.
		Payload CommandPayload

		raw string

		// Parsed indicates whether the payload was successfully parsed into typed [Command] structs.
		Parsed bool
	}

	// CommandPayload contains the raw serialized command string of a hook or key binding,
	// along with any typed commands parsed from it.
	CommandPayload struct {
		raw      string
		sequence CommandSequence
		parsed   bool
	}

	// HookScope provides accessors for registering, removing, and listing hooks
	// within a specific scope (global, session, window, or pane).
	HookScope struct{ target optionTarget }

	// HookInfo captures a point-in-time snapshot of a registered tmux hook.
	HookInfo struct {
		// Name is the event name triggering the hook (e.g. "after-new-session", "pane-focus-in").
		Name string

		// Index is the slot index for this hook within the hook array (e.g. hook[0]).
		Index int

		// Scope indicates the target scope where this hook is installed.
		Scope Scope

		// Payload contains the command sequence executed when the hook fires.
		Payload CommandPayload
	}
)

// Valid reports whether this key table name is a non-empty, valid tmux format identifier.
func (t KeyTable) Valid() bool { return validFormatName(string(t)) }

// Raw returns the exact serialized payload even when its syntax is
// richer than the non-evaluating parser supports. No command is run by parsing.
func (p CommandPayload) Raw() string                 { return p.raw }
func (p CommandPayload) Commands() ([]Command, bool) { return p.sequence.Commands(), p.parsed }

func parsePayload(raw string) CommandPayload {
	out := CommandPayload{raw: raw, sequence: CommandSequence{commands: nil}, parsed: false}

	parts, err := wire.SplitSequence(raw)
	if err != nil {
		return out
	}

	commands := []Command{}

	for _, part := range parts {
		words, err := wire.ParseWords(part)
		if err != nil || len(words) == 0 {
			return out
		}

		c, err := NewCommand(words[0], words[1:]...)
		if err != nil {
			return out
		}

		commands = append(commands, c)
	}

	out.sequence = CommandSequence{commands: commands}
	out.parsed = true

	return out
}

// GlobalHooks returns a [HookScope] targeting global server-wide hooks.
func (s *Server) GlobalHooks() HookScope {
	return HookScope{target: optionTarget{server: s, scope: ScopeGlobalSession, h: zeroHandle}}
}

// Hooks returns a [HookScope] targeting hooks installed on this specific session.
func (s Session) Hooks() HookScope { return HookScope{target: s.Options().target} }

// Hooks returns a [HookScope] targeting hooks installed on this specific window.
func (w Window) Hooks() HookScope { return HookScope{target: w.Options().target} }

// Hooks returns a [HookScope] targeting hooks installed on this specific pane.
func (p Pane) Hooks() HookScope { return HookScope{target: p.Options().target} }

// Set registers a command sequence to execute when the named hook event triggers at index.
func (h HookScope) Set(
	ctx context.Context,
	name string,
	index int,
	commands CommandSequence,
) error {
	node, err := h.setNode(name, index, commands)
	if err != nil {
		return opError("HookScope.Set", err)
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.Set", err)
	}
	defer op.close()

	_, err = h.target.server.execute(
		opCtx,
		op,
		plan{nodes: []wireNode{node}, mode: replyEmpty, allowStart: false},
		g,
		nil,
	)

	return opError("HookScope.Set", err)
}

// Unset removes the hook installed at the specified event name and index slot.
func (h HookScope) Unset(ctx context.Context, name string, index int) error {
	node, err := h.unsetNode(name, index)
	if err != nil {
		return opError("HookScope.Unset", err)
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.Unset", err)
	}
	defer op.close()

	p := plan{nodes: []wireNode{node}, mode: replyEmpty, allowStart: false}
	_, err = h.target.server.execute(opCtx, op, p, g, nil)

	return opError("HookScope.Unset", err)
}

func (h HookScope) setNode(name string, index int, commands CommandSequence) (wireNode, error) {
	if !validFormatName(name) || index < 0 || index > 1<<30 || len(commands.commands) == 0 {
		return wireNode{}, invalid("hook name/index/commands")
	}

	node := leaf(command("set-hook", append(h.target.args(), "--", hookSlot(name, index))...))
	node.args = append(node.args, wireArg{text: "", nested: commands.nodes()})

	return node, nil
}

func (h HookScope) unsetNode(name string, index int) (wireNode, error) {
	if !validFormatName(name) || index < 0 || index > 1<<30 {
		return wireNode{}, invalid("hook name/index")
	}

	return leaf(
		command("set-hook", append(h.target.args(), "-u", "--", hookSlot(name, index))...),
	), nil
}

func hookSlot(name string, index int) string {
	return name + "[" + strconv.Itoa(index) + "]"
}

// SetWhole replaces all commands on the named hook event in this scope.
func (h HookScope) SetWhole(ctx context.Context, name string, commands CommandSequence) error {
	if !validFormatName(name) || len(commands.commands) == 0 {
		return opError("HookScope.SetWhole", invalid("hook name/commands"))
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.SetWhole", err)
	}
	defer op.close()

	node := leaf(command("set-hook", append(h.target.args(), "--", name)...))
	node.args = append(node.args, wireArg{text: "", nested: commands.nodes()})
	_, err = h.target.server.execute(
		opCtx,
		op,
		plan{nodes: []wireNode{node}, mode: replyEmpty, allowStart: false},
		g,
		nil,
	)

	return opError("HookScope.SetWhole", err)
}

// Append appends a command sequence to the named hook event in this scope (-a flag).
func (h HookScope) Append(ctx context.Context, name string, commands CommandSequence) error {
	if !validFormatName(name) || len(commands.commands) == 0 {
		return opError("HookScope.Append", invalid("hook name/commands"))
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.Append", err)
	}
	defer op.close()

	node := leaf(command("set-hook", append(h.target.args(), "-a", "--", name)...))
	node.args = append(node.args, wireArg{text: "", nested: commands.nodes()})
	_, err = h.target.server.execute(
		opCtx,
		op,
		plan{nodes: []wireNode{node}, mode: replyEmpty, allowStart: false},
		g,
		nil,
	)

	return opError("HookScope.Append", err)
}

// Run executes the named hook event immediately in this scope (-R flag).
func (h HookScope) Run(ctx context.Context, name string) error {
	if !validFormatName(name) {
		return opError("HookScope.Run", invalid("hook name"))
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.Run", err)
	}
	defer op.close()

	args := append(h.target.args(), "-R", "--", name)
	_, err = h.target.server.execute(opCtx, op, emptyPlan(command("set-hook", args...)), g, nil)

	return opError("HookScope.Run", err)
}

// Remove deletes all command slots registered under the named hook event in this scope.
func (h HookScope) Remove(ctx context.Context, name string) error {
	if !validFormatName(name) {
		return opError("HookScope.Remove", invalid("hook name"))
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return opError("HookScope.Remove", err)
	}
	defer op.close()

	args := append(h.target.args(), "-u", "--", name)
	_, err = h.target.server.execute(opCtx, op, emptyPlan(command("set-hook", args...)), g, nil)

	return opError("HookScope.Remove", err)
}

// List queries all hooks currently registered in this scope.
func (h HookScope) List(ctx context.Context) ([]HookInfo, error) {
	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return nil, opError("HookScope.List", err)
	}
	defer op.close()

	r, err := h.target.server.execute(
		opCtx,
		op,
		plainPlan(command("show-hooks", h.target.args()...)),
		g,
		nil,
	)
	if err != nil {
		return nil, opError("HookScope.List", err)
	}

	return h.parseHooksOutput("HookScope.List", r.Stdout)
}

// ListFiltered queries hooks registered in this scope filtered to the specified event name.
func (h HookScope) ListFiltered(ctx context.Context, name string) ([]HookInfo, error) {
	if !validFormatName(name) {
		return nil, opError("HookScope.ListFiltered", invalid("hook name"))
	}

	opCtx, op, g, err := h.target.prepare(ctx)
	if err != nil {
		return nil, opError("HookScope.ListFiltered", err)
	}
	defer op.close()

	args := append(h.target.args(), "--", name)

	r, err := h.target.server.execute(opCtx, op, plainPlan(command("show-hooks", args...)), g, nil)
	if err != nil {
		return nil, opError("HookScope.ListFiltered", err)
	}

	return h.parseHooksOutput("HookScope.ListFiltered", r.Stdout)
}

func (h HookScope) parseHooksOutput(label string, stdout []byte) ([]HookInfo, error) {
	out := []HookInfo{}

	for line := range bytes.SplitSeq(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}

		key, value, ok := strings.Cut(string(line), " ")
		if !ok {
			continue
		}

		name := key
		index := 0

		if i := strings.LastIndexByte(key, '['); i >= 0 {
			name = key[:i]

			idx, err := arrayIndex(key, name)
			if err != nil {
				return nil, afterError(label, err)
			}

			index = idx
		}

		out = append(
			out,
			HookInfo{Name: name, Index: index, Scope: h.target.scope, Payload: parsePayload(value)},
		)
	}

	return out, nil
}

func (b BindingInfo) Raw() string { return b.raw }

func validateBind(table KeyTable, key Key, commands CommandSequence, opts BindOptions) error {
	isCommandlessEdit := len(commands.commands) == 0 &&
		(opts.Note != "" || opts.ClearNote || opts.Repeat)
	if !table.Valid() || !key.Valid() || (!isCommandlessEdit && len(commands.commands) == 0) ||
		!wire.ValidString(opts.Note) {
		return invalid("binding")
	}

	return nil
}

func bindArgs(table KeyTable, key Key, opts BindOptions) []string {
	args := []string{"-T", string(table)}
	if opts.Repeat {
		args = append(args, "-r")
	}

	if opts.Note != "" {
		args = append(args, "-N", opts.Note)
	} else if opts.ClearNote {
		args = append(args, "-N", "")
	}

	return append(args, "--", string(key))
}

// Bind registers a key binding in the specified key table, executing commands when pressed.
//
// If commands is empty, [BindOptions.Note], [BindOptions.ClearNote], or [BindOptions.Repeat]
// can be used to update an existing binding's note or repeat flag without replacing its command.
func (s *Server) Bind(
	ctx context.Context,
	table KeyTable,
	key Key,
	commands CommandSequence,
	opts BindOptions,
) error {
	if err := validateBind(table, key, commands, opts); err != nil {
		return opError("Server.Bind", err)
	}

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return opError("Server.Bind", err)
	}
	defer op.close()

	args := bindArgs(table, key, opts)
	g := s.serverGuard()

	if len(commands.commands) == 0 {
		_, err = s.execute(
			opCtx,
			op,
			emptyPlan(command("bind-key", args...)),
			g,
			nil,
		)

		return opError("Server.Bind", err)
	}

	node := leaf(command("bind-key", args...))
	node.args = append(node.args, wireArg{text: "", nested: commands.nodes()})
	_, err = s.execute(
		opCtx,
		op,
		plan{nodes: []wireNode{node}, mode: replyEmpty, allowStart: false},
		g,
		nil,
	)

	return opError("Server.Bind", err)
}

// Unbind removes a key binding from the specified key table.
func (s *Server) Unbind(ctx context.Context, table KeyTable, key Key) error {
	return s.UnbindWith(ctx, table, key, UnbindOptions{})
}

// UnbindWith removes key bindings with options such as -a (remove all bindings) and -q (quiet).
func (s *Server) UnbindWith(
	ctx context.Context,
	table KeyTable,
	key Key,
	opts UnbindOptions,
) error {
	if !opts.All && !key.Valid() {
		return opError("Server.Unbind", invalid("key"))
	}

	if table != "" && !table.Valid() {
		return opError("Server.Unbind", invalid("key table"))
	}

	var args []string

	if opts.All {
		args = append(args, "-a")
	}

	if opts.Quiet {
		args = append(args, "-q")
	}

	if table != "" {
		args = append(args, "-T", string(table))
	}

	if !opts.All {
		args = append(args, "--", string(key))
	}

	return s.endpointAction(ctx, "Server.Unbind", "unbind-key", args...)
}

// Bindings queries and returns all key bindings currently registered in the specified key table.
//
// If a binding's command text uses complex shell or tmux syntax outside what our non-evaluating
// parser supports, [BindingInfo.Parsed] will be false and [BindingInfo.Raw] provides the verbatim text.
func (s *Server) Bindings(ctx context.Context, table KeyTable) ([]BindingInfo, error) {
	return s.FindBindings(ctx, BindingsOptions{Table: table})
}

func listKeysArgs(opts BindingsOptions) []string {
	var args []string

	if opts.Table != "" {
		args = append(args, "-T", string(opts.Table))
	}

	if opts.Key != "" {
		args = append(args, "--", string(opts.Key))
	}

	return args
}

func (s *Server) listKeys(
	ctx context.Context,
	op *operation,
	info ServerInfo,
	args []string,
) (Result, error) {
	if info.Version.Major != 3 || info.Version.Minor != 7 {
		return s.execute(
			ctx,
			op,
			plainPlan(command("list-keys", args...)),
			newGuard(info.Identity),
			nil,
		)
	}

	marker := rand.Text() + "\t"

	r, err := s.execute(
		ctx,
		op,
		plainPlan(
			command("list-keys", append([]string{"-F", marker + listKeysTemplate}, args...)...),
		),
		newGuard(info.Identity),
		nil,
	)
	if err != nil {
		return r, err
	}

	if len(r.Stdout) == 0 {
		r, err = s.execute(
			ctx,
			op,
			plainPlan(command("show-messages")),
			newGuard(info.Identity),
			nil,
		)
		if err != nil {
			return r, err
		}
	}

	r.Stdout = markedLines(r.Stdout, marker)

	return r, nil
}

func markedLines(stdout []byte, marker string) []byte {
	var out []byte

	for line := range bytes.SplitSeq(stdout, []byte{'\n'}) {
		if _, rest, ok := bytes.Cut(line, []byte(marker)); ok {
			out = append(append(out, rest...), '\n')
		}
	}

	return out
}

func validateBindingsOptions(opts BindingsOptions) error {
	if opts.Table != "" && !opts.Table.Valid() {
		return invalid("key table")
	}

	if opts.Key != "" && !opts.Key.Valid() {
		return invalid("key")
	}

	return nil
}

// FindBindings returns the key bindings matching opts: a table, a key, or only the first match.
// It returns an empty slice when nothing matches.
func (s *Server) FindBindings(ctx context.Context, opts BindingsOptions) ([]BindingInfo, error) {
	if err := validateBindingsOptions(opts); err != nil {
		return nil, opError("Server.FindBindings", err)
	}

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.FindBindings", err)
	}
	defer op.close()

	info, err := s.verifiedInfo(opCtx, op)
	if err != nil {
		return nil, opError("Server.FindBindings", err)
	}

	r, err := s.listKeys(opCtx, op, info, listKeysArgs(opts))
	if err != nil {
		if bindingQueryNoMatch(err, opts) {
			return []BindingInfo{}, nil
		}

		return nil, opError("Server.FindBindings", err)
	}

	out := parseBindingsLines(r.Stdout, opts.Table, opts.Table)
	if opts.NotesOnly {
		out, err = s.notedBindings(opCtx, op, info, out)
		if err != nil {
			return nil, opError("Server.FindBindings", err)
		}
	}

	if opts.FirstMatch && len(out) > 1 {
		out = out[:1]
	}

	return out, nil
}

// BindingNotes queries key bindings that have attached notes (tmux list-keys -N).
func (s *Server) BindingNotes(ctx context.Context, opts BindingsOptions) ([]BindingNote, error) {
	if err := validateBindingsOptions(opts); err != nil {
		return nil, opError("Server.BindingNotes", err)
	}

	if !wire.ValidString(opts.Prefix) {
		return nil, opError("Server.BindingNotes", invalid("prefix"))
	}

	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return nil, opError("Server.BindingNotes", err)
	}
	defer op.close()

	info, err := s.verifiedInfo(opCtx, op)
	if err != nil {
		return nil, opError("Server.BindingNotes", err)
	}

	r, err := s.listKeys(opCtx, op, info, bindingNotesArgs(opts))
	if err != nil {
		if bindingQueryNoMatch(err, opts) {
			return []BindingNote{}, nil
		}

		return nil, opError("Server.BindingNotes", err)
	}

	return parseNotesOutput(r.Stdout, opts), nil
}

func bindingNotesArgs(opts BindingsOptions) []string {
	args := []string{"-N"}
	if opts.FirstMatch {
		args = append(args, "-1")
	}

	if opts.Table != "" {
		args = append(args, "-T", string(opts.Table))
	}

	if opts.Prefix != "" {
		args = append(args, "-P", opts.Prefix)
	}

	if opts.Key != "" {
		args = append(args, "--", string(opts.Key))
	}

	return args
}

func bindingQueryNoMatch(err error, opts BindingsOptions) bool {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrOutputLimit, ErrProtocol, ErrClosed} {
		if errors.Is(err, cause) {
			return false
		}
	}

	commandError, ok := errors.AsType[*CommandError](err)
	if !ok || commandError.Command != "list-keys" || commandError.Timeout != TimeoutSourceNone ||
		len(commandError.Result.Stdout) != 0 {
		return false
	}

	message := strings.TrimSuffix(string(commandError.Result.Stderr), "\n")

	return (opts.Table != "" && message == "table "+string(opts.Table)+" doesn't exist") ||
		(opts.Key != "" && message == "unknown key: "+string(opts.Key))
}

func parseNotesOutput(stdout []byte, opts BindingsOptions) []BindingNote {
	var notes []BindingNote

	for line := range bytes.SplitSeq(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'}) {
		trimmed := strings.TrimRight(string(line), "\r\n")
		if len(trimmed) == 0 {
			continue
		}

		notes = append(notes, parseBindingNote(trimmed, opts))
	}

	return notes
}

func parseBindingNote(trimmed string, opts BindingsOptions) BindingNote {
	if opts.Prefix != "" && strings.HasPrefix(trimmed, opts.Prefix) {
		rest := strings.TrimLeft(strings.TrimPrefix(trimmed, opts.Prefix), " ")
		key, note, _ := strings.Cut(rest, " ")

		return BindingNote{
			Raw:  trimmed,
			Key:  strings.TrimSpace(opts.Prefix + key),
			Note: strings.TrimSpace(note),
		}
	}

	if i := strings.Index(trimmed, "  "); i >= 0 {
		return BindingNote{
			Raw:  trimmed,
			Key:  strings.TrimSpace(trimmed[:i]),
			Note: strings.TrimSpace(trimmed[i:]),
		}
	}

	if opts.Key != "" && strings.Contains(trimmed, string(opts.Key)) {
		idx := strings.Index(trimmed, string(opts.Key))

		return BindingNote{
			Raw:  trimmed,
			Key:  strings.TrimSpace(trimmed[:idx+len(opts.Key)]),
			Note: strings.TrimSpace(trimmed[idx+len(opts.Key):]),
		}
	}

	first, rest, hasRest := strings.Cut(trimmed, " ")
	if !hasRest {
		return BindingNote{Raw: trimmed, Key: trimmed, Note: ""}
	}

	second, note, hasNote := strings.Cut(rest, " ")
	if hasNote {
		return BindingNote{
			Raw:  trimmed,
			Key:  first + " " + second,
			Note: note,
		}
	}

	return BindingNote{Raw: trimmed, Key: first, Note: second}
}

func parseBindingsLines(stdout []byte, defaultTable KeyTable, filterTable KeyTable) []BindingInfo {
	var out []BindingInfo

	for line := range bytes.SplitSeq(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}

		b := parseBinding(string(line), defaultTable)
		if (filterTable == "" || b.Table == filterTable) && b.Key != "" {
			out = append(out, b)
		}
	}

	return out
}

func (s *Server) notedBindings(
	ctx context.Context,
	op *operation,
	info ServerInfo,
	bindings []BindingInfo,
) ([]BindingInfo, error) {
	noted := make(map[KeyTable]map[Key]bool)
	out := []BindingInfo{}

	for _, binding := range bindings {
		keys, queried := noted[binding.Table]
		if !queried {
			args := []string{"-N", "-P", "", "-T", string(binding.Table)}

			result, err := s.listKeys(ctx, op, info, args)
			if err != nil && !bindingQueryNoMatch(err, BindingsOptions{Table: binding.Table}) {
				return nil, err
			}

			keys = make(map[Key]bool)

			for line := range bytes.SplitSeq(result.Stdout, []byte{'\n'}) {
				key, _, ok := strings.Cut(strings.TrimLeft(string(line), " "), " ")
				if ok {
					keys[Key(key)] = true
				}
			}

			noted[binding.Table] = keys
		}

		if keys[binding.Key] {
			out = append(out, binding)
		}
	}

	return out, nil
}

func parseBinding(raw string, table KeyTable) BindingInfo {
	b := BindingInfo{
		Table:   table,
		Key:     "",
		Repeat:  false,
		Parsed:  false,
		raw:     raw,
		Payload: CommandPayload{raw: raw, sequence: CommandSequence{commands: nil}, parsed: false},
	}

	headerTable, key, repeat, commandRaw, ok := parseBindingHeader(raw, table)
	if !ok {
		return b
	}

	b.Table = headerTable
	b.Key = key
	b.Repeat = repeat
	b.Payload = parseBindingPayload(commandRaw)
	b.Parsed = b.Payload.parsed

	return b
}

func parseBindingHeader(raw string, defaultTable KeyTable) (KeyTable, Key, bool, string, bool) {
	cmd, rest, ok := nextBindingWord(raw)
	if !ok || cmd != "bind-key" {
		return "", "", false, "", false
	}

	table := defaultTable
	repeat := false

	key, rest, ok := parseBindingHeaderFlags(rest, &table, &repeat)
	if !ok {
		return "", "", false, "", false
	}

	if table == "" {
		table = KeyTablePrefix
	}

	commandRaw := strings.TrimLeft(rest, " \t")
	if commandRaw == "" || !table.Valid() || !key.Valid() {
		return "", "", false, "", false
	}

	return table, key, repeat, commandRaw, true
}

func parseBindingHeaderFlags(rest string, table *KeyTable, repeat *bool) (Key, string, bool) {
	for {
		word, next, ok := nextBindingWord(rest)
		if !ok {
			return "", "", false
		}

		rest = next

		switch word {
		case "-r":
			*repeat = true
		case "-n":
			*table = "root"
		case "-T":
			value, after, hasValue := nextBindingWord(rest)
			if !hasValue {
				return "", "", false
			}

			*table = KeyTable(value)
			rest = after
		case "-N":
			_, after, hasValue := nextBindingWord(rest)
			if !hasValue {
				return "", "", false
			}

			rest = after
		case "--":
			value, after, hasValue := nextBindingWord(rest)
			if !hasValue {
				return "", "", false
			}

			return Key(value), after, true
		default:
			return Key(word), rest, true
		}
	}
}

func nextBindingWord(rest string) (string, string, bool) {
	word, next, ok, err := wire.NextWord(rest)
	if err != nil || !ok {
		return "", "", false
	}

	return word, next, true
}

func parseBindingPayload(raw string) CommandPayload {
	out := CommandPayload{raw: raw, sequence: CommandSequence{commands: nil}, parsed: false}

	parts, err := wire.SplitBindingSequence(raw)
	if err != nil || len(parts) == 0 {
		return out
	}

	commands := make([]Command, 0, len(parts))

	for _, part := range parts {
		words, err := wire.ParseWords(part)
		if err != nil || len(words) == 0 {
			return out
		}

		c, err := NewCommand(words[0], words[1:]...)
		if err != nil {
			return out
		}

		commands = append(commands, c)
	}

	out.sequence = CommandSequence{commands: commands}
	out.parsed = true

	return out
}
