package tmux

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zigai/gotmux/internal/schema"
	"github.com/zigai/gotmux/internal/wire"
)

const (
	supportedStablePattern = `^([a-zA-Z_-]+-)?(([4-9]|[1-9][0-9]+)[.][0-9]+|3[.]([6-9]|[1-9][0-9]+))([^0-9].*)?$` +
		`|^master$|^next$`
	unsupportedStartupVersion = "TGO-GUARD-1:unsupported-version\n"
	minMajorVersion           = 3
	minMinorVersion           = 6

	unversionedPrefix = "openbsd-"
)

var versionPattern = regexp.MustCompile(`^(?:([a-zA-Z_-]+)-)?(\d+)\.(\d+)([a-z]?)(.*)$`)

// Version retains the exact version string reported by tmux alongside parsed numeric components.
// Recognized is true only for canonical stable releases (e.g. "3.6", "3.6a"); git/vendor builds return false.
// OpenBSD base builds report "openbsd-<OS release>"; they keep zero Major and Minor
// and the whole string as Suffix, because the release number is not a tmux version.
type (
	Version struct {
		// Raw is the original unparsed version string (e.g. "tmux 3.6a").
		Raw string

		Major int
		Minor int

		// Patch is the single-letter release suffix if present (e.g. "a").
		Patch string

		// Suffix is any remaining vendor or development suffix (e.g. "-rc1").
		Suffix string

		// Recognized indicates whether the version matched a canonical stable release pattern.
		Recognized bool
	}

	// Capabilities provides an immutable point-in-time snapshot of supported features.
	Capabilities struct {
		// Identity is the verified daemon instance where capabilities were observed.
		Identity ServerIdentity

		// Version is the daemon's reported tmux version.
		Version Version

		// Transport is the active execution transport.
		Transport Transport

		// Support describes library operations available through this transport.
		Support TransportSupport

		// Commands is a sorted list of command names recognized by the daemon.
		Commands []string
	}
)

// ParseVersion parses a raw tmux version string (such as "tmux 3.6a" or "3.6") into
// structured [Version] components. Leading "tmux " prefixes and whitespace are stripped.
func ParseVersion(raw string) Version {
	v := Version{Raw: raw, Major: 0, Minor: 0, Patch: "", Suffix: "", Recognized: false}
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "tmux "))

	if strings.EqualFold(s, "master") || strings.EqualFold(s, "next") {
		v.Major = 3
		v.Minor = 9
		v.Suffix = s
		v.Recognized = true

		return v
	}

	if strings.HasPrefix(s, unversionedPrefix) {
		v.Suffix = s

		return v
	}

	if fast, ok := parseSimpleVersion(raw, s); ok {
		return fast
	}

	return parseRegexVersion(raw, s)
}

func parseRegexVersion(raw string, s string) Version {
	v := Version{Raw: raw, Major: 0, Minor: 0, Patch: "", Suffix: "", Recognized: false}

	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return v
	}

	prefix := m[1]

	var err error

	v.Major, err = strconv.Atoi(m[2])
	if err != nil {
		return v
	}

	v.Minor, err = strconv.Atoi(m[3])
	if err != nil {
		return v
	}

	v.Patch = m[4]

	suffix := m[5]
	switch {
	case prefix != "" && suffix != "":
		v.Suffix = prefix + "-" + strings.TrimPrefix(suffix, "-")
	case prefix != "":
		v.Suffix = prefix
	default:
		v.Suffix = suffix
	}

	v.Recognized = prefix == "" && suffix == ""

	return v
}

func parseSimpleVersion(raw string, s string) (Version, bool) {
	majorStr, rest, ok := strings.Cut(s, ".")
	if !ok {
		return Version{}, false
	}

	major, ok := parsePositiveDigits(majorStr)
	if !ok {
		return Version{}, false
	}

	minorStr, tail := splitLeadingDigits(rest)

	minor, ok := parsePositiveDigits(minorStr)
	if !ok {
		return Version{}, false
	}

	patch, ok := parseSimplePatch(tail)
	if !ok {
		return Version{}, false
	}

	return Version{
		Raw:        raw,
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Suffix:     "",
		Recognized: true,
	}, true
}

func splitLeadingDigits(s string) (string, string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}

	return s[:i], s[i:]
}

func parseSimplePatch(tail string) (string, bool) {
	if tail == "" {
		return "", true
	}

	if len(tail) == 1 && tail[0] >= 'a' && tail[0] <= 'z' {
		return tail, true
	}

	return "", false
}

func parsePositiveDigits(s string) (int, bool) {
	if s == "" || len(s) > 9 {
		return 0, false
	}

	val := 0

	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}

		val = val*10 + int(c-'0') //nolint:mnd // base 10 conversion
	}

	return val, true
}

// AtLeast reports whether the version's major and minor numbers are greater than
// or equal to the specified numbers. It is false for an unversioned OpenBSD build.
func (v Version) AtLeast(major int, minor int) bool {
	return v.Major > major || (v.Major == major && v.Minor >= minor)
}

// String returns the raw version string originally parsed.
func (v Version) String() string { return v.Raw }

func (v Version) unversioned() bool {
	return v.Major == 0 && v.Minor == 0 && strings.HasPrefix(v.Suffix, unversionedPrefix)
}

func supportedVersion(v Version) error {
	if v.unversioned() {
		return unsupportedVersion(
			"tmux version (cannot verify 3.6+ from an OpenBSD release string)",
			v,
		)
	}

	if v.Major > minMajorVersion || (v.Major == minMajorVersion && v.Minor >= minMinorVersion) {
		return nil
	}

	return unsupportedVersion("tmux version (requires 3.6+)", v)
}

func daemonVersion(d *recordDecoder) (Version, error) {
	v := ParseVersion(d.at(idxIdentityVersion, "version"))
	if v.unversioned() && d.at(idxIdentityFeature, schema.FeatureEvidence) != "" {
		return v, nil
	}

	return v, supportedVersion(v)
}

// Version reports the version of the selected tmux binary without starting or contacting a daemon.
// It runs "tmux -V" via a quick subprocess. For servers already bound to an active daemon,
// it returns the version reported by the live daemon probe instead.
func (s *Server) Version(ctx context.Context) (Version, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return Version{}, opError("Server.Version", err)
	}
	defer op.close()

	if s.bound != nil {
		info, err := s.verifiedInfo(opCtx, op)
		return info.Version, opError("Server.Version", err)
	}

	v, err := s.executableVersion(opCtx, op)

	return v, opError("Server.Version", err)
}

// Usage returns the native tmux command-line usage syntax by invoking "tmux -h".
// It executes a quick subprocess without starting or contacting a daemon.
func (s *Server) Usage(ctx context.Context) (string, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return "", opError("Server.Usage", err)
	}
	defer op.close()

	r, err := s.executeProcess(opCtx, op, []string{"-h"}, nil)
	if err != nil {
		return "", opError("Server.Usage", err)
	}

	usage := strings.TrimSpace(string(r.Stdout))
	if usage == "" {
		return "", opError("Server.Usage", decodeError("usage", "usage", ErrProtocol))
	}

	return usage, nil
}

func (s *Server) executableVersion(ctx context.Context, op *operation) (Version, error) {
	r, err := s.executeProcess(ctx, op, []string{"-V"}, nil)
	if err != nil {
		return Version{}, err
	}

	v := ParseVersion(strings.TrimSuffix(string(r.Stdout), "\n"))
	if v.Raw == "" {
		return Version{}, decodeError("version", "version", ErrProtocol)
	}

	return v, nil
}

// Capabilities probes the answering daemon to discover its supported feature set,
// version, and complete list of registered command names via list-commands.
// Requires a running server; does not start one automatically.
func (s *Server) Capabilities(ctx context.Context) (Capabilities, error) {
	opCtx, op, err := s.begin(ctx)
	if err != nil {
		return Capabilities{}, opError("Server.Capabilities", err)
	}
	defer op.close()

	fields := []string{"command_list_name"}
	req := readRequest{
		kind:          ObjectKind("commands"),
		fields:        fields,
		node:          leaf(command("list-commands", "-F", wire.RecordFormat(fields))),
		omitsIdentity: false,
	}

	info, sections, err := s.readRecords(opCtx, "Server.Capabilities", op, []readRequest{req})
	if err != nil {
		return Capabilities{}, opError("Server.Capabilities", err)
	}

	c := Capabilities{
		Identity:  info.Identity,
		Version:   info.Version,
		Transport: s.Transport(),
		Support:   s.Support(),
		Commands:  make([]string, 0, len(sections[0])),
	}

	for _, row := range sections[0] {
		name := row.values[0]
		if _, err := NewCommand(name); err != nil {
			return Capabilities{}, afterError(
				"Server.Capabilities",
				decodeError("commands", "command_list_name", err),
			)
		}

		c.Commands = append(c.Commands, name)
	}

	sort.Strings(c.Commands)

	return c, nil
}

func startupVersionCondition() string {
	return startupCondition("#{version}", "#{"+schema.FeatureEvidence+"}")
}

// startupCondition takes the version and feature evidence as format expressions; an
// unversioned build passes on the same non-empty evidence that daemonVersion accepts.
func startupCondition(version string, evidence string) string {
	return "#{?#{m:" + unversionedPrefix + "*," + version + "}," +
		"#{?" + evidence + ",1,0}," +
		"#{m/r:" + supportedStablePattern + "," + version + "}}"
}

// HasCommand reports whether the daemon advertises a native command. It does not
// imply a typed library wrapper or availability over the selected transport.
func (c Capabilities) HasCommand(name string) bool {
	return slices.Contains(c.Commands, name)
}
