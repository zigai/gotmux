package tmux

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// TmuxVars holds the $TMUX and $TMUX_PANE environment variables tmux sets for
// the processes it runs, which locate the caller's server, session, and pane.
type TmuxVars struct {
	// TMUX is the value of $TMUX (formatted as "socket,pid,session").
	TMUX string

	// TMUXPane is the value of $TMUX_PANE (e.g. "%0").
	TMUXPane string
}

// TmuxVarsInfo holds the structured fields parsed from [TmuxVars].
type TmuxVarsInfo struct {
	// SocketPath is the absolute path to the tmux server socket.
	SocketPath string

	// PID is the server process ID reported in the $TMUX variable.
	PID int

	// SessionID is the session ID parsed from the $TMUX variable (prefixed with "$").
	SessionID SessionID

	// PaneID is the pane ID parsed from $TMUX_PANE, or [ValueStateUnavailable] if $TMUX_PANE was empty.
	PaneID Value[PaneID]
}

// CurrentInfo holds verified point-in-time metadata for the pane the caller runs in.
type CurrentInfo struct {
	// Identity is the verified server identity of the answering daemon.
	Identity ServerIdentity

	// Pane is the metadata for the current pane where the caller is running.
	Pane PaneInfo

	// Window is the metadata for the window containing the current pane.
	Window WindowInfo

	// Session is the metadata for the session containing the window, if resolved.
	Session Value[SessionInfo]

	// Link is the metadata for the window link slot within the session, if resolved.
	Link Value[WindowLinkInfo]

	// Client is the metadata for the attached client terminal displaying the current pane, if resolved.
	Client Value[ClientInfo]
}

// ParseTmuxVars parses $TMUX ("socket,pid,session") and $TMUX_PANE.
// Splits trailing comma fields from the end to preserve commas in socket paths.
// Returns [ErrNotInsideTmux] if vars.TMUX is empty. Does not perform I/O.
func ParseTmuxVars(vars TmuxVars) (TmuxVarsInfo, error) {
	if vars.TMUX == "" {
		return TmuxVarsInfo{}, ErrNotInsideTmux
	}

	if strings.ContainsRune(vars.TMUX, 0) {
		return TmuxVarsInfo{}, invalid("TMUX environment")
	}

	end := strings.LastIndexByte(vars.TMUX, ',')
	if end < 0 {
		return TmuxVarsInfo{}, invalid("TMUX trailing session")
	}

	pre := vars.TMUX[:end]
	start := strings.LastIndexByte(pre, ',')

	var (
		socket string
		pid    int
		sid    SessionID
	)

	if start >= 0 {
		sock, p, s, is3Part, err := parseTmux3Part(vars.TMUX, start, end)
		if is3Part {
			if err != nil {
				return TmuxVarsInfo{}, err
			}

			socket = sock
			pid = p
			sid = s
		}
	}

	if socket == "" {
		sock, p, err := parseTmux2Part(vars.TMUX, start, end)
		if err != nil {
			return TmuxVarsInfo{}, err
		}

		socket = sock
		pid = p
	}

	paneID := UnavailableValue[PaneID]()

	if vars.TMUXPane != "" {
		id := PaneID(vars.TMUXPane)
		if !id.Valid() {
			return TmuxVarsInfo{
				SocketPath: "",
				PID:        0,
				SessionID:  "",
				PaneID:     UnavailableValue[PaneID](),
			}, invalid(
				"TMUX_PANE",
			)
		}

		paneID = PresentValue(id)
	}

	return TmuxVarsInfo{SocketPath: socket, PID: pid, SessionID: sid, PaneID: paneID}, nil
}

// Current discovers and verifies the current tmux context (pane, window, session)
// from this process's $TMUX and $TMUX_PANE.
//
// It starts a temporary server handle targeting the socket named in $TMUX, takes a snapshot,
// and returns verified [CurrentInfo]. Returns [ErrNotInsideTmux] if run outside tmux.
func Current(ctx context.Context) (CurrentInfo, error) {
	return CurrentFrom(ctx, TmuxVars{TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE")})
}

// CurrentFrom is [Current] with the given variables instead of this process's environment.
// Returns [ErrServerChanged] if the environment PID does not match the answering daemon.
func CurrentFrom(ctx context.Context, vars TmuxVars) (CurrentInfo, error) {
	hints, err := ParseTmuxVars(vars)
	if err != nil {
		return CurrentInfo{}, opError("CurrentFrom", err)
	}

	s, err := New(Config{SocketPath: hints.SocketPath})
	if err != nil {
		return CurrentInfo{}, opError("CurrentFrom", err)
	}

	return s.CurrentFrom(ctx, vars)
}

// CurrentFrom verifies the provided [TmuxVars] against this specific server instance,
// asserting that the socket path and daemon PID match before resolving the pane, window, and session.
// Returns [ErrInvalidHandle] for a socket mismatch and [ErrServerChanged] for a PID mismatch.
func (s *Server) CurrentFrom(ctx context.Context, vars TmuxVars) (CurrentInfo, error) {
	hints, err := ParseTmuxVars(vars)
	if err != nil {
		return CurrentInfo{}, opError("Server.CurrentFrom", err)
	}

	if s == nil || s.endpoint.String() != hints.SocketPath {
		return CurrentInfo{}, opError("Server.CurrentFrom", ErrInvalidHandle)
	}

	res, err := s.Read(ctx, currentReadRequest(hints))
	if err != nil {
		return CurrentInfo{}, opError("Server.CurrentFrom", err)
	}

	if hints.PID != res.Server.Identity.PID {
		return CurrentInfo{}, opError("Server.CurrentFrom", ErrServerChanged)
	}

	paneID, ok := hints.PaneID.Get()
	if !ok {
		info, err := resolveActiveContext(res, hints)
		if err != nil {
			return CurrentInfo{}, opError("Server.CurrentFrom", err)
		}

		return info, nil
	}

	info, err := resolvePaneContext(res, paneID)
	if err != nil {
		return CurrentInfo{}, opError("Server.CurrentFrom", err)
	}

	return info, nil
}

func currentReadRequest(hints TmuxVarsInfo) ReadRequest {
	if paneID, ok := hints.PaneID.Get(); ok {
		paneMatch := eqFormat("pane_id", string(paneID))
		windowMatch := "#{P:#{?" + paneMatch + ",1,}}"
		sessionMatch := "#{W:" + windowMatch + "}"

		return ReadRequest{
			Sessions: PresentValue(QueryOptions{Filter: Format(sessionMatch)}),
			Windows:  PresentValue(QueryOptions{Filter: Format(windowMatch)}),
			Panes:    PresentValue(QueryOptions{Filter: Format(paneMatch)}),
		}
	}

	if hints.SessionID.Valid() {
		sessMatch := eqFormat("session_id", string(hints.SessionID))
		activeWin := andFormat(sessMatch, "#{window_active}")

		return ReadRequest{
			Sessions: PresentValue(QueryOptions{Filter: Format(sessMatch)}),
			Windows:  PresentValue(QueryOptions{Filter: Format(activeWin)}),
			Panes: PresentValue(
				QueryOptions{Filter: Format(andFormat(activeWin, "#{pane_active}"))},
			),
		}
	}

	return ReadRequest{
		Sessions: PresentValue(QueryOptions{}),
		Windows:  PresentValue(QueryOptions{Filter: Format("#{window_active}")}),
		Panes: PresentValue(
			QueryOptions{Filter: Format(andFormat("#{window_active}", "#{pane_active}"))},
		),
	}
}

func isNumeric(s string) bool {
	if len(s) == 0 {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func parseTmux3Part(raw string, start int, end int) (string, int, SessionID, bool, error) {
	if !isNumeric(raw[start+1 : end]) {
		return "", 0, "", false, nil
	}

	parsedPID, err := strconv.ParseInt(raw[start+1:end], 10, 32)
	p := int(parsedPID)

	sock := raw[:start]
	if err != nil || p <= 0 || !filepath.IsAbs(sock) {
		return "", 0, "", true, invalid("TMUX socket or PID")
	}

	// tmux writes -1 for a client without a session, as while it loads its configuration.
	if raw[end+1:] == "-1" {
		return sock, p, "", true, nil
	}

	s := SessionID("$" + raw[end+1:])
	if !s.Valid() {
		return "", 0, "", true, invalid("TMUX session ID")
	}

	return sock, p, s, true, nil
}

func parseTmux2Part(raw string, start int, end int) (string, int, error) {
	pStr := raw[end+1:]
	parsedPID, err := strconv.ParseInt(pStr, 10, 32)
	p := int(parsedPID)

	sock := raw[:end]
	if err != nil || p <= 0 || !filepath.IsAbs(sock) || strconv.Itoa(p) != pStr {
		if start < 0 {
			return "", 0, invalid("TMUX trailing PID")
		}

		return "", 0, invalid("TMUX socket or PID")
	}

	return sock, p, nil
}

func resolvePaneContext(res ReadResult, paneID PaneID) (CurrentInfo, error) {
	p, ok := lookupPaneByID(res.Panes, paneID)
	if !ok {
		return CurrentInfo{}, ErrNotFound
	}

	w, ok := lookupWindowByID(res.Windows, p.WindowID)
	if !ok {
		return CurrentInfo{}, ErrInconsistent
	}

	out := CurrentInfo{
		Identity: res.Server.Identity,
		Pane:     p,
		Window:   w,
		Session:  UnavailableValue[SessionInfo](),
		Link:     UnavailableValue[WindowLinkInfo](),
		Client:   UnavailableValue[ClientInfo](),
	}

	var links []WindowLinkInfo

	for _, l := range res.Links {
		if l.WindowID == w.ID {
			links = append(links, l)
		}
	}

	if len(links) == 1 {
		out.Link = PresentValue(links[0])

		session, ok := lookupSessionByID(res.Sessions, links[0].SessionID)
		if !ok {
			return CurrentInfo{}, ErrInconsistent
		}

		out.Session = PresentValue(session)
	}

	return out, nil
}

func resolveActiveContext(res ReadResult, hints TmuxVarsInfo) (CurrentInfo, error) {
	var (
		targetSession SessionInfo
		foundSession  bool
	)

	if hints.SessionID.Valid() {
		targetSession, foundSession = lookupSessionByID(res.Sessions, hints.SessionID)
	} else if len(res.Sessions) == 1 {
		targetSession = res.Sessions[0]
		foundSession = true
	}

	if !foundSession {
		return CurrentInfo{}, invalid("TMUX_PANE required for verified pane context")
	}

	activeLink, ok := lookupActiveLink(res.Links, targetSession.ID)
	if !ok {
		return CurrentInfo{}, invalid("TMUX_PANE required for verified pane context")
	}

	w, ok := lookupWindowByID(res.Windows, activeLink.WindowID)
	if !ok {
		return CurrentInfo{}, invalid("TMUX_PANE required for verified pane context")
	}

	activePane, ok := lookupActivePane(res.Panes, w.ID)
	if !ok {
		return CurrentInfo{}, invalid("TMUX_PANE required for verified pane context")
	}

	return CurrentInfo{
		Identity: res.Server.Identity,
		Pane:     activePane,
		Window:   w,
		Session:  PresentValue(targetSession),
		Link:     PresentValue(activeLink),
		Client:   UnavailableValue[ClientInfo](),
	}, nil
}

func lookupSessionByID(sessions []SessionInfo, id SessionID) (SessionInfo, bool) {
	for _, s := range sessions {
		if s.ID == id {
			return s, true
		}
	}

	var zero SessionInfo

	return zero, false
}

func lookupWindowByID(windows []WindowInfo, id WindowID) (WindowInfo, bool) {
	for _, w := range windows {
		if w.ID == id {
			return w, true
		}
	}

	var zero WindowInfo

	return zero, false
}

func lookupPaneByID(panes []PaneInfo, id PaneID) (PaneInfo, bool) {
	for _, p := range panes {
		if p.ID == id {
			return p, true
		}
	}

	var zero PaneInfo

	return zero, false
}

func lookupActiveLink(links []WindowLinkInfo, sessionID SessionID) (WindowLinkInfo, bool) {
	for _, l := range links {
		if l.SessionID == sessionID && l.Active {
			return l, true
		}
	}

	var zero WindowLinkInfo

	return zero, false
}

func lookupActivePane(panes []PaneInfo, windowID WindowID) (PaneInfo, bool) {
	for _, p := range panes {
		if p.WindowID == windowID && p.Active {
			return p, true
		}
	}

	var zero PaneInfo

	return zero, false
}
