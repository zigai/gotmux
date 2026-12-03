package tmux

import (
	"bytes"
	"context"
	"strings"

	"github.com/zigai/gotmux/internal/wire"
)

// EnvironmentScope represents a scoped tmux environment variable table (either global
// server-wide or scoped to a specific session).
type (
	EnvironmentScope struct{ target optionTarget }

	// EnvironmentValue captures the state of an environment variable in tmux.
	EnvironmentValue struct {
		// Value is the string content of the variable if set, or [ValueStateUnavailable] if absent.
		Value Value[string]

		// Unset is true if the variable was explicitly marked for removal (-r flag).
		// tmux represents removed variables with a leading minus sign (e.g. "-VAR").
		Unset bool

		// Hidden indicates whether the queried variable is in tmux's hidden environment table (-h flag).
		Hidden bool
	}

	// EnvironmentEntry represents one environment variable entry returned by a scoped List operation.
	EnvironmentEntry struct {
		// Name is the environment variable name (e.g. "PATH", "REMOVED_VAR").
		Name string

		// Value captures the value content, unset marker (-r), and hidden status of the variable.
		// An empty variable has Value.Value == PresentValue("").
		// A removed variable (-r) has Value.Unset == true and Value.Value == UnavailableValue[string]().
		Value EnvironmentValue
	}

	// ListEnvironmentOptions configures environment variable listing behavior.
	//
	//exhaustruct:optional
	ListEnvironmentOptions struct {
		// Hidden includes variables from the hidden environment table (-h flag).
		Hidden bool
	}

	// GetEnvironmentOptions configures [EnvironmentScope.GetWith].
	//
	//exhaustruct:optional
	GetEnvironmentOptions struct {
		// Hidden reads the variable from the hidden environment table (-h flag).
		Hidden bool
	}
)

// Environment returns the global server environment scope (set-environment -g).
// Variables set here are inherited by all newly created sessions.
func (s *Server) Environment() EnvironmentScope {
	var zero handle
	return EnvironmentScope{target: optionTarget{server: s, h: zero, scope: ScopeGlobalSession}}
}

// Environment returns the environment scope for this specific session.
// Variables set here override global environment variables for panes created in this session.
func (s Session) Environment() EnvironmentScope {
	return EnvironmentScope{target: optionTarget{server: s.h.server, h: s.h, scope: ScopeSession}}
}

// Get retrieves one variable by name, preserving embedded newlines and empty values.
func (scope EnvironmentScope) Get(ctx context.Context, name string) (EnvironmentValue, error) {
	return scope.GetWith(ctx, name, GetEnvironmentOptions{})
}

// GetWith retrieves one variable by name with custom options, such as reading
// the hidden environment table.
func (scope EnvironmentScope) GetWith(
	ctx context.Context,
	name string,
	opts GetEnvironmentOptions,
) (EnvironmentValue, error) {
	hidden := opts.Hidden

	if !storedEnvName(name) {
		return EnvironmentValue{}, opError("EnvironmentScope.Get", invalid("environment name"))
	}

	opCtx, op, g, err := scope.target.prepare(ctx)
	if err != nil {
		return EnvironmentValue{}, opError("EnvironmentScope.Get", err)
	}
	defer op.close()

	args := scope.base()

	if hidden {
		args = append(args, "-h")
	}

	args = append(args, "--", name)

	r, err := scope.target.server.execute(
		opCtx,
		op,
		plainPlan(command("show-environment", args...)),
		g,
		nil,
	)
	if err != nil {
		if string(r.Stderr) == "unknown variable: "+name+"\n" {
			return EnvironmentValue{
				Value:  UnavailableValue[string](),
				Unset:  false,
				Hidden: hidden,
			}, nil
		}

		return EnvironmentValue{}, opError("EnvironmentScope.Get", err)
	}

	data := bytes.TrimSuffix(r.Stdout, []byte{'\n'})
	if len(r.Stdout) == 0 {
		return EnvironmentValue{
			Value:  UnavailableValue[string](),
			Unset:  false,
			Hidden: hidden,
		}, nil
	}

	if bytes.Equal(data, []byte("-"+name)) {
		return EnvironmentValue{Value: UnavailableValue[string](), Unset: true, Hidden: hidden}, nil
	}

	prefix := name + "="
	if !strings.HasPrefix(string(data), prefix) {
		return EnvironmentValue{}, afterError("EnvironmentScope.Get", ErrProtocol)
	}

	return EnvironmentValue{
		Value:  PresentValue(string(data[len(prefix):])),
		Unset:  false,
		Hidden: hidden,
	}, nil
}

// List returns all environment variables registered in this scope.
func (scope EnvironmentScope) List(ctx context.Context) ([]EnvironmentEntry, error) {
	return scope.ListWith(ctx, ListEnvironmentOptions{})
}

// ListWith returns environment variables registered in this scope matching the given listing options.
func (scope EnvironmentScope) ListWith(
	ctx context.Context,
	opts ListEnvironmentOptions,
) ([]EnvironmentEntry, error) {
	opCtx, op, g, err := scope.target.prepare(ctx)
	if err != nil {
		return nil, opError("EnvironmentScope.List", err)
	}
	defer op.close()

	args := scope.base()
	if opts.Hidden {
		args = append(args, "-h")
	}

	// Plain output cannot distinguish embedded newlines from entries; -s quotes values unambiguously.
	args = append(args, "-s")

	r, err := scope.target.server.execute(
		opCtx,
		op,
		plainPlan(command("show-environment", args...)),
		g,
		nil,
	)
	if err != nil {
		return nil, opError("EnvironmentScope.List", err)
	}

	out, err := parseShellEnvironment(r.Stdout, opts.Hidden)
	if err != nil {
		return nil, afterError("EnvironmentScope.List", err)
	}

	return out, nil
}

// storedEnvName accepts every name tmux stores, including non-identifiers such as
// exported bash functions (BASH_FUNC_name%%) inherited from a client environment.
// Whitespace and control bytes never appear in a well-formed record header.
func storedEnvName(name string) bool {
	if name == "" {
		return false
	}

	for _, c := range []byte(name) {
		if c <= ' ' || c == '=' || c == 0x7f {
			return false
		}
	}

	return true
}

// parseShellEnvironment decodes show-environment -s records: NAME="escaped"; export NAME; or unset NAME;.
func parseShellEnvironment(data []byte, hidden bool) ([]EnvironmentEntry, error) {
	var out []EnvironmentEntry

	rest := string(data)
	for rest != "" {
		if after, ok := strings.CutPrefix(rest, "unset "); ok {
			name, tail, found := strings.Cut(after, ";\n")
			if !found || !storedEnvName(name) {
				return nil, ErrProtocol
			}

			out = append(out, EnvironmentEntry{
				Name: name,
				Value: EnvironmentValue{
					Value:  UnavailableValue[string](),
					Unset:  true,
					Hidden: hidden,
				},
			})
			rest = tail

			continue
		}

		name, after, found := strings.Cut(rest, "=\"")
		if !found || !storedEnvName(name) {
			return nil, ErrProtocol
		}

		value, tail, err := unescapeShellValue(after)
		if err != nil {
			return nil, err
		}

		tail, found = strings.CutPrefix(tail, "; export "+name+";\n")
		if !found {
			return nil, ErrProtocol
		}

		out = append(out, EnvironmentEntry{
			Name:  name,
			Value: EnvironmentValue{Value: PresentValue(value), Unset: false, Hidden: hidden},
		})
		rest = tail
	}

	return out, nil
}

// unescapeShellValue reads a double-quoted value up to its closing quote, reversing tmux's backslash escapes.
func unescapeShellValue(s string) (string, string, error) {
	var b strings.Builder

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			i++
			if i == len(s) {
				return "", "", ErrProtocol
			}
		}

		b.WriteByte(s[i])
	}

	return "", "", ErrProtocol
}

// Set assigns a value to an environment variable in this scope.
func (scope EnvironmentScope) Set(ctx context.Context, name string, value string) error {
	return scope.change(ctx, name, value, "", "EnvironmentScope.Set")
}

// SetHidden assigns a value to a hidden environment variable (-h flag).
// Hidden variables are stored in tmux but are not automatically exported to child processes.
func (scope EnvironmentScope) SetHidden(ctx context.Context, name string, value string) error {
	return scope.change(ctx, name, value, "-h", "EnvironmentScope.SetHidden")
}

// Unset deletes the specified variable from tmux's environment table (-u flag).
// Contrast with [EnvironmentScope.Remove]: Unset removes the variable from tmux, whereas
// Remove explicitly instructs tmux to strip the variable from child process environments.
func (scope EnvironmentScope) Unset(ctx context.Context, name string) error {
	return scope.change(ctx, name, "", "-u", "EnvironmentScope.Unset")
}

// Remove marks the variable to be stripped from new program environments (-r flag).
func (scope EnvironmentScope) Remove(ctx context.Context, name string) error {
	return scope.change(ctx, name, "", "-r", "EnvironmentScope.Remove")
}

func setEnvironmentArgs(
	scopeArgs []string,
	name string,
	value string,
	flag string,
) ([]string, error) {
	if !storedEnvName(name) || !wire.ValidString(value) {
		return nil, invalid("environment entry")
	}

	args := append([]string{}, scopeArgs...)
	if flag != "" {
		args = append(args, flag)
	}

	args = append(args, "--", name)
	if flag != "-u" && flag != "-r" {
		args = append(args, value)
	}

	return args, nil
}

func (scope EnvironmentScope) change(
	ctx context.Context,
	name string,
	value string,
	flag string,
	opName string,
) error {
	args, err := setEnvironmentArgs(scope.base(), name, value, flag)
	if err != nil {
		return opError(opName, err)
	}

	opCtx, op, g, err := scope.target.prepare(ctx)
	if err != nil {
		return opError(opName, err)
	}
	defer op.close()

	_, err = scope.target.server.execute(
		opCtx,
		op,
		emptyPlan(command("set-environment", args...)),
		g,
		nil,
	)

	return opError(opName, err)
}

func (scope EnvironmentScope) base() []string {
	if scope.target.scope == ScopeGlobalSession {
		return []string{"-g"}
	}

	return []string{"-t", scope.target.h.id}
}
