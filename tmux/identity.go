package tmux

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	guardOK            = "TGO-GUARD-1:ok\n"
	guardServerChanged = "TGO-GUARD-1:server-changed\n"
	guardLinkChanged   = "TGO-GUARD-1:link-changed\n"
	guardClientChanged = "TGO-GUARD-1:client-changed\n"
	guardPaneChanged   = "TGO-GUARD-1:pane-changed\n"
)

// ServerIdentity captures the runtime identity of a specific tmux daemon instance.
//
// PID and start time have tmux's reported precision (normally whole seconds).
// Their reuse can collide if a daemon crashes and another starts within the same
// second with the recycled PID; this guards against accidental cross-daemon mutation,
// not hostile or cryptographic attackers.
//
// Generation is a process-local counter that is nonzero for control-bound handles
// and never reused within this process.
type ServerIdentity struct {
	// Endpoint records how the socket was originally selected.
	Endpoint Endpoint

	// ReportedSocket is the socket path reported by the daemon (#{socket_path}).
	ReportedSocket string

	// PID is the server process ID reported by tmux (#{pid}).
	PID int

	// Started is the start timestamp reported by tmux (#{start_time}).
	Started time.Time

	// Generation is nonzero for control-bound handles, uniquely identifying its connection lifetime.
	Generation uint64
}

type linkCheck struct {
	session SessionID
	index   int
	window  WindowID
}
type clientCheck struct {
	name    ClientName
	pid     int
	created int64
	//exhaustruct:optional
	requireWritable bool
	//exhaustruct:optional
	allowControl bool
	//exhaustruct:optional
	sessionID SessionID
}

type paneCheck struct {
	id        PaneID
	windowID  WindowID
	sessionID SessionID
	pid       int
	tty       string
	dead      bool
}

type guard struct {
	//exhaustruct:optional
	identity ServerIdentity
	//exhaustruct:optional
	versionOnly bool
	//exhaustruct:optional
	links []linkCheck
	//exhaustruct:optional
	clients []clientCheck
	//exhaustruct:optional
	panes []paneCheck
}

func newGuard(id ServerIdentity) *guard {
	return &guard{identity: id}
}

func versionGuard() *guard {
	return &guard{versionOnly: true}
}

func (s *Server) serverGuard() *guard {
	if s.bound != nil {
		return newGuard(*s.bound)
	}

	if s.lifetime != nil {
		return newGuard(s.lifetime.verified().Identity)
	}

	if s.conn != nil {
		return newGuard(s.conn.verified().Identity)
	}

	return versionGuard()
}

// Equal reports whether two identities describe the exact same daemon lifetime
// and the same control connection generation.
func (i ServerIdentity) Equal(other ServerIdentity) bool {
	return i.sameDaemon(other) && i.Generation == other.Generation
}

func (i ServerIdentity) sameDaemon(other ServerIdentity) bool {
	return i.Endpoint == other.Endpoint && i.ReportedSocket == other.ReportedSocket &&
		i.PID == other.PID &&
		i.Started.Equal(other.Started)
}

func (i ServerIdentity) valid() bool {
	return i.PID > 0 && !i.Started.IsZero() && i.ReportedSocket != ""
}

func (e Endpoint) isZero() bool {
	return e.SocketPath == "" && e.SocketName == "" && e.TempDir == "" && e.UID == 0
}

func (i ServerIdentity) isZero() bool {
	return i.PID == 0 && i.Started.IsZero() && i.ReportedSocket == "" && i.Endpoint.isZero() &&
		i.Generation == 0
}

func needsFormatEscape(b byte) bool {
	return b == '#' || b == '{' || b == '}' || b == ',' || b == ':' || b == '%'
}

// formatBytes encodes syntax-bearing bytes as expansions and preserves other bytes.
// Braces, commas, #, colons, %, and arbitrary non-NUL bytes cannot alter a comparison.
func formatBytes(s string) string {
	first := -1

	for i := range len(s) {
		if needsFormatEscape(s[i]) {
			first = i
			break
		}
	}

	if first < 0 {
		return s
	}

	const formatEscapePadding = 16

	var b strings.Builder

	b.Grow(len(s) + formatEscapePadding)
	b.WriteString(s[:first])

	for i := first; i < len(s); i++ {
		if !needsFormatEscape(s[i]) {
			b.WriteByte(s[i])
			continue
		}

		b.WriteString("#{a:")
		b.WriteString(strconv.Itoa(int(s[i])))
		b.WriteByte('}')
	}

	return b.String()
}

func eqFormat(variable string, value string) string {
	return "#{==:#{" + variable + "}," + formatBytes(value) + "}"
}
func andFormat(a string, b string) string { return "#{&&:" + a + "," + b + "}" }

// clientFilter selects one client by exact name in list-clients, whose format context is that client's own session.
func clientFilter(name string) string { return eqFormat("client_name", name) }

func (i ServerIdentity) condition() string {
	return andFormat(
		andFormat(
			eqFormat("pid", strconv.Itoa(i.PID)),
			eqFormat("start_time", strconv.FormatInt(i.Started.Unix(), 10)),
		),
		eqFormat("socket_path", i.ReportedSocket),
	)
}

func markerNode(s string) wireNode {
	return leaf(command("display-message", "-p", strings.TrimSuffix(s, "\n")))
}

func conditionNode(condition string, yes []wireNode, no []wireNode, target string) wireNode {
	n := wireNode{name: "if-shell", args: []wireArg{{text: "-F", nested: nil}}}
	if target != "" {
		n.args = append(
			n.args,
			wireArg{text: "-t", nested: nil},
			wireArg{text: target, nested: nil},
		)
	}

	n.args = append(
		n.args,
		wireArg{text: condition, nested: nil},
		wireArg{text: "", nested: yes},
		wireArg{text: "", nested: no},
	)

	return n
}

func clientCheckCondition(c clientCheck) string {
	cond := andFormat(
		eqFormat("client_name", string(c.name)),
		andFormat(
			eqFormat("client_pid", strconv.Itoa(c.pid)),
			eqFormat("client_created", strconv.FormatInt(c.created, 10)),
		),
	)
	if c.requireWritable {
		cond = andFormat(cond, eqFormat("client_readonly", "0"))
		if !c.allowControl {
			cond = andFormat(cond, eqFormat("client_control_mode", "0"))
		}

		if c.sessionID != "" {
			cond = andFormat(cond, eqFormat("session_id", string(c.sessionID)))
		}
	}

	return cond
}

func paneCheckCondition(p paneCheck) string {
	cond := andFormat(
		eqFormat("pane_id", string(p.id)),
		eqFormat("window_id", string(p.windowID)),
	)

	deadVal := "0"
	if p.dead {
		deadVal = "1"
	}

	cond = andFormat(cond, eqFormat("pane_dead", deadVal))

	if p.pid > 0 {
		cond = andFormat(cond, eqFormat("pane_pid", strconv.Itoa(p.pid)))
	}

	if p.tty != "" {
		cond = andFormat(cond, eqFormat("pane_tty", p.tty))
	}

	return cond
}

func (g *guard) wrap(p plan) plan {
	nodes := append([]wireNode{markerNode(guardOK)}, p.nodes...)

	for _, pCheck := range slices.Backward(g.panes) {
		cond := paneCheckCondition(pCheck)
		target := string(pCheck.id)

		if pCheck.sessionID != "" {
			// Evaluate inside the observed session so linked windows do not resolve
			// through a different session context.
			cond = "#{W:#{P:#{?" + cond + ",1,}}}"
			target = string(pCheck.sessionID) + ":"
		}

		nodes = []wireNode{
			conditionNode(
				cond,
				nodes,
				[]wireNode{markerNode(guardPaneChanged)},
				target,
			),
		}
	}

	for _, c := range slices.Backward(g.clients) {
		cond := clientCheckCondition(c)
		// L: iterates clients in the answering daemon, not an arbitrary current client.
		cond = "#{L:#{?" + cond + ",1,}}"
		nodes = []wireNode{
			conditionNode(cond, nodes, []wireNode{markerNode(guardClientChanged)}, ""),
		}
	}

	for _, l := range slices.Backward(g.links) {
		// Iterate memberships inside the exact session. Missing/renumbered indexes
		// produce false rather than allowing tmux's fuzzy/index fallback to retarget.
		cond := andFormat(
			eqFormat("window_id", string(l.window)),
			eqFormat("window_index", strconv.Itoa(l.index)),
		)
		cond = "#{W:#{?" + cond + ",1,}}"
		nodes = []wireNode{
			conditionNode(
				cond,
				nodes,
				[]wireNode{markerNode(guardLinkChanged)},
				string(l.session)+":",
			),
		}
	}

	if g.versionOnly {
		p.nodes = []wireNode{
			conditionNode(
				startupVersionCondition(),
				nodes,
				[]wireNode{markerNode(unsupportedStartupVersion)},
				"",
			),
		}

		return p
	}

	p.nodes = []wireNode{
		conditionNode(
			g.identity.condition(),
			nodes,
			[]wireNode{markerNode(guardServerChanged)},
			"",
		),
	}

	return p
}

func (g *guard) unwrap(r Result, err error) (Result, error) {
	cases := []struct {
		prefix string
		cause  error
	}{
		{guardServerChanged, ErrServerChanged},
		{guardLinkChanged, ErrLinkChanged},
		{guardClientChanged, ErrClientChanged},
		{guardPaneChanged, ErrPaneChanged},
		{unsupportedStartupVersion, unsupported("tmux version (requires 3.6+)")},
	}
	for _, c := range cases {
		if bytes.HasPrefix(r.Stdout, []byte(c.prefix)) {
			r.Stdout = bytes.Clone(r.Stdout[len(c.prefix):])

			return r, &CommandError{
				Command: "guard",
				Result:  cloneResult(r),
				Outcome: notSentOutcome(),
				Timeout: TimeoutSourceNone,
				Err:     errors.Join(c.cause, err),
			}
		}
	}

	if bytes.HasPrefix(r.Stdout, []byte(guardOK)) {
		r.Stdout = slices.Clip(r.Stdout[len(guardOK):])

		if err != nil {
			if ce, ok := errors.AsType[*CommandError](err); ok {
				ce.Result = cloneResult(r)
			}
		}

		return r, err
	}

	if err != nil {
		if len(g.panes) > 0 && errors.Is(err, ErrNotFound) {
			return r, &CommandError{
				Command: "guard",
				Result:  cloneResult(r),
				Outcome: notSentOutcome(),
				Timeout: TimeoutSourceNone,
				Err:     errors.Join(ErrPaneChanged, err),
			}
		}

		if len(g.links) > 0 && errors.Is(err, ErrNotFound) {
			return r, &CommandError{
				Command: "guard",
				Result:  cloneResult(r),
				Outcome: notSentOutcome(),
				Timeout: TimeoutSourceNone,
				Err:     errors.Join(ErrLinkChanged, err),
			}
		}

		return r, err
	}

	return r, &CommandError{
		Command: "guard",
		Result:  cloneResult(r),
		Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
		Timeout: TimeoutSourceNone,
		Err:     ErrProtocol,
	}
}
