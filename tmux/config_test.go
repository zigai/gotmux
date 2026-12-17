package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zigai/gotmux/internal/schema"
)

func TestNewIsPureAndCopiesConfig(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "fake")

	marker := filepath.Join(dir, "ran")
	if e := os.WriteFile(binary, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700); e != nil {
		t.Fatal(e)
	}

	env := []string{"PATH=" + dir, "DATA=before"}

	s, e := New(
		Config{
			Binary:     "fake",
			Dir:        dir,
			Env:        env,
			SocketName: "selected",
			SocketPath: "",
			ConfigFile: "",
			Limits: Limits{
				CommandTimeout: 0,
				OutputBytes:    0,
				InputBytes:     0,
				Concurrent:     0,
			},
			UTF8:             UTF8Default,
			Colors256:        false,
			TerminalFeatures: nil,
			LogLevel:         LogLevelNone,
			LoginShell:       false,
		},
	)
	if e != nil {
		t.Fatal(e)
	}

	env[1] = "DATA=after"

	if _, e = os.Stat(marker); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("constructor executed binary")
	}

	if s.config.Env[1] != "DATA=before" || s.config.Binary != binary {
		t.Fatal("configuration not frozen")
	}

	if s.Limits() != DefaultLimits() {
		t.Fatal("defaults")
	}
}

func TestNewValidation(t *testing.T) {
	for _, cfg := range []Config{
		{SocketPath: "relative"},
		{SocketPath: "/tmp/a", SocketName: "a"},
		{Env: []string{"A=1", "A=2"}},
		{Env: []string{"bad"}},
		{Env: []string{"A=\x00"}},
		{Limits: Limits{OutputBytes: -1}},
		{Limits: Limits{Concurrent: -1}},
		{Limits: Limits{CommandTimeout: -1}},
		{Limits: Limits{InputBytes: -1}},
		{Limits: Limits{OutputBytes: 1<<40 + 1}},
		{Limits: Limits{InputBytes: 1<<40 + 1}},
		{Limits: Limits{Concurrent: 1<<20 + 1}},
		{SocketName: "../escape"},
		{Binary: "tm\x00ux"},
		{Dir: "/tmp/\x00x"},
	} {
		if cfg.Binary == "" {
			cfg.Binary = "/bin/sh"
		}

		if _, e := New(cfg); !errors.Is(e, ErrInvalidArgument) {
			t.Errorf("config accepted or wrong classification: %v", e)
		}
	}

	if _, err := ResolveEndpoint(Config{
		SocketName: "s",
		Env:        []string{"TMUX_TMPDIR=rel"},
		Dir:        "/tmp/\x00x",
	}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("ResolveEndpoint Dir with NUL: err=%v, want ErrInvalidArgument", err)
	}
}

func TestEnvironmentSelection(t *testing.T) {
	s, e := New(
		Config{
			Binary:     "/bin/sh",
			Env:        []string{"TMUX=/tmp/a,b,c,123,5", "TMUX_PANE=%9"},
			SocketPath: "",
			SocketName: "",
			ConfigFile: "",
			Dir:        "",
			Limits: Limits{
				CommandTimeout: 0,
				OutputBytes:    0,
				InputBytes:     0,
				Concurrent:     0,
			},
			UTF8:             UTF8Default,
			Colors256:        false,
			TerminalFeatures: nil,
			LogLevel:         LogLevelNone,
			LoginShell:       false,
		},
	)
	if e != nil {
		t.Fatal(e)
	}

	if s.Endpoint().SocketPath != "/tmp/a,b,c" {
		t.Fatal(s.Endpoint())
	}

	s, e = New(
		Config{
			Binary:     "/bin/sh",
			SocketPath: "/tmp/explicit",
			Env:        []string{"TMUX=malformed"},
			SocketName: "",
			ConfigFile: "",
			Dir:        "",
			Limits: Limits{
				CommandTimeout: 0,
				OutputBytes:    0,
				InputBytes:     0,
				Concurrent:     0,
			},
			UTF8:             UTF8Default,
			Colors256:        false,
			TerminalFeatures: nil,
			LogLevel:         LogLevelNone,
			LoginShell:       false,
		},
	)
	if e != nil || s.Endpoint().SocketPath != "/tmp/explicit" {
		t.Fatalf("%v %v", s, e)
	}
}

func TestEnvironmentNilVersusEmpty(t *testing.T) {
	t.Setenv("TMUX_GO_CAPTURE_TEST", "present")
	t.Setenv("TMUX", "")

	a, e := New(
		Config{
			Binary:     "/bin/sh",
			SocketPath: "/tmp/a",
			SocketName: "",
			ConfigFile: "",
			Env:        nil,
			Dir:        "",
			Limits: Limits{
				CommandTimeout: 0,
				OutputBytes:    0,
				InputBytes:     0,
				Concurrent:     0,
			},
			UTF8:             UTF8Default,
			Colors256:        false,
			TerminalFeatures: nil,
			LogLevel:         LogLevelNone,
			LoginShell:       false,
		},
	)
	if e != nil {
		t.Fatal(e)
	}

	b, e := New(
		Config{
			Binary:     "/bin/sh",
			SocketPath: "/tmp/a",
			Env:        []string{},
			SocketName: "",
			ConfigFile: "",
			Dir:        "",
			Limits: Limits{
				CommandTimeout: 0,
				OutputBytes:    0,
				InputBytes:     0,
				Concurrent:     0,
			},
			UTF8:             UTF8Default,
			Colors256:        false,
			TerminalFeatures: nil,
			LogLevel:         LogLevelNone,
			LoginShell:       false,
		},
	)
	if e != nil {
		t.Fatal(e)
	}

	if len(b.config.Env) != 0 {
		t.Fatal("explicit environment was augmented")
	}

	found := false
	for _, v := range a.config.Env {
		found = found || v == "TMUX_GO_CAPTURE_TEST=present"
	}

	if !found {
		t.Fatal("nil environment not captured")
	}
}

func TestParseTmuxVars(t *testing.T) {
	testParseEnvironment3Part(t)
	testParseEnvironment2Part(t)
	testParseEnvironmentInvalid(t)
}

func testParseEnvironment3Part(t *testing.T) {
	t.Helper()

	h, e := ParseTmuxVars(TmuxVars{TMUX: "/tmp/a,b,123,0", TMUXPane: "%17"})
	if e != nil || h.SocketPath != "/tmp/a,b" || h.SessionID != "$0" {
		t.Fatalf("%#v %v", h, e)
	}

	if p, ok := h.PaneID.Get(); !ok || p != "%17" {
		t.Fatal(h)
	}

	hs, es := ParseTmuxVars(TmuxVars{TMUX: "/tmp/a,b,123,-1", TMUXPane: ""})
	if es != nil || hs.SocketPath != "/tmp/a,b" || hs.PID != 123 || hs.SessionID != "" {
		t.Fatalf("%#v %v", hs, es)
	}
}

func testParseEnvironment2Part(t *testing.T) {
	t.Helper()

	h2, e2 := ParseTmuxVars(TmuxVars{TMUX: "/tmp/a,b,123", TMUXPane: "%17"})
	if e2 != nil || h2.SocketPath != "/tmp/a,b" || h2.PID != 123 || h2.SessionID != "" {
		t.Fatalf("%#v %v", h2, e2)
	}

	h3, e3 := ParseTmuxVars(TmuxVars{TMUX: "/tmp/default,456", TMUXPane: ""})
	if e3 != nil || h3.SocketPath != "/tmp/default" || h3.PID != 456 || h3.SessionID != "" {
		t.Fatalf("%#v %v", h3, e3)
	}
}

func testParseEnvironmentInvalid(t *testing.T) {
	t.Helper()

	if _, e := ParseTmuxVars(TmuxVars{TMUX: "", TMUXPane: ""}); !errors.Is(e, ErrNotInsideTmux) {
		t.Fatal(e)
	}

	for _, s := range []string{"x", "/tmp/a,0,1", "relative,1,1", "/tmp/a,1,01", "/tmp/a,1,no"} {
		if _, e := ParseTmuxVars(TmuxVars{TMUX: s, TMUXPane: ""}); e == nil {
			t.Fatal("accepted", s)
		}
	}
}

func TestParseTmuxVarsPIDRange(t *testing.T) {
	for _, value := range []string{
		"/socket,2147483648,0", "/socket,9223372036854775807,0", "/socket,999999999999999999999999,0",
		"/socket,2147483648", "/socket,9223372036854775807", "/socket,999999999999999999999999",
	} {
		if _, err := ParseTmuxVars(
			TmuxVars{TMUX: value, TMUXPane: ""},
		); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			t.Fatalf("PID out of range accepted: %q, %v", value, err)
		}
	}

	for _, value := range []string{"/socket,2147483647,0", "/socket,2147483647"} {
		info, err := ParseTmuxVars(TmuxVars{TMUX: value, TMUXPane: ""})
		if err != nil || info.PID != 2147483647 {
			t.Fatalf("maximum PID = %d, %v", info.PID, err)
		}
	}
}

func TestVersionGates(t *testing.T) {
	for _, s := range []string{"3.7", "tmux 3.7c", "3.8", "4.0"} {
		if !ParseVersion(s).AtLeast(3, 7) {
			t.Fatal(s)
		}
	}

	for _, s := range []string{"3.7-next", "next-3.8", "3.7vendor"} {
		if err := supportedVersion(ParseVersion(s)); err != nil {
			t.Fatal("expected supported:", s, err)
		}
	}

	for _, s := range []string{"3.6b", "3.6", "3.5a", "2.9", "unknown"} {
		if supportedVersion(ParseVersion(s)) == nil {
			t.Fatal("expected unsupported:", s)
		}
	}

	v := ParseVersion("tmux 3.7c-vendor")
	if v.Raw != "tmux 3.7c-vendor" || v.Suffix != "-vendor" || v.Recognized {
		t.Fatal(v)
	}

	spaced := ParseVersion("  tmux 3.7  ")
	if spaced.Raw != "  tmux 3.7  " || spaced.Major != 3 || spaced.Minor != 7 ||
		!spaced.Recognized {
		t.Fatalf("ParseVersion(%q) = %+v, want 3.7 recognized", spaced.Raw, spaced)
	}
}

func TestOpenBSDReleaseIsNotTmuxVersion(t *testing.T) {
	v := ParseVersion("tmux openbsd-6.9")
	if v.Major != 0 || v.Minor != 0 || v.AtLeast(3, 7) || v.Recognized {
		t.Fatalf("ParseVersion(%q) = %+v, want no tmux version", v.Raw, v)
	}

	if err := supportedVersion(v); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("supportedVersion(%q) = %v, want ErrUnsupported", v.Raw, err)
	}

	for _, tc := range []struct {
		version   string
		evidence  string
		supported bool
	}{
		{version: "openbsd-7.8", evidence: "1048576", supported: true},
		{version: "openbsd-6.9", evidence: "", supported: false},
		{version: "3.6b", evidence: "1048576", supported: false},
		{version: "3.7", evidence: "", supported: true},
	} {
		d := &recordDecoder{
			kind: "server",
			record: rawRecord{
				raw: map[string]string{"version": tc.version, schema.FeatureEvidence: tc.evidence},
			},
		}

		_, err := daemonVersion(d)
		if (err == nil) != tc.supported {
			t.Errorf(
				"daemonVersion(%q, evidence %q) = %v, want supported=%v",
				tc.version,
				tc.evidence,
				err,
				tc.supported,
			)
		}
	}
}

// The fake daemon answers new-session as tmux does when the startup condition fails;
// the integration suite evaluates the condition on a real daemon.
func TestNewSessionStartupGateForUnversionedBuild(t *testing.T) {
	for _, tc := range []struct {
		version     string
		wantStarted bool
	}{
		{version: "openbsd-7.8", wantStarted: true},
		{version: "3.5a", wantStarted: false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			binary, started := filepath.Join(dir, "tmux"), filepath.Join(dir, "started")
			script := "#!/bin/sh\n" +
				"case \"$1\" in -V) echo 'tmux " + tc.version + "'; exit 0;; esac\n" +
				"case \"$*\" in *new-session*) printf '%s' \"$*\" > '" + started + "'; printf '%s' '" +
				strings.TrimSuffix(unsupportedStartupVersion, "\n") + "\n'; exit 0;; esac\n" +
				"echo 'no server running on " + dir + "/s' >&2; exit 1\n"

			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			s, err := New(Config{
				Binary:     binary,
				SocketPath: filepath.Join(dir, "s"),
				SocketName: "",
				ConfigFile: "",
				Env:        []string{},
				Dir:        dir,
				Limits: Limits{
					CommandTimeout: 0,
					OutputBytes:    0,
					InputBytes:     0,
					Concurrent:     0,
				},
				UTF8:             UTF8Default,
				Colors256:        false,
				TerminalFeatures: nil,
				LogLevel:         LogLevelNone,
				LoginShell:       false,
			})
			if err != nil {
				t.Fatal(err)
			}

			_, err = s.NewSession(t.Context(), NewSessionOptions{})
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("NewSession = %v, want ErrUnsupported", err)
			}

			_, statErr := os.Stat(started)
			if gotStarted := statErr == nil; gotStarted != tc.wantStarted {
				t.Fatalf(
					"daemon start attempted = %v, want %v (err %v)",
					gotStarted,
					tc.wantStarted,
					err,
				)
			}
		})
	}
}

func TestCommandOwnershipAndDomains(t *testing.T) {
	args := []string{"a;b", "$HOME", "#{pane_id}", ""}

	c, e := NewCommand("display-message", args...)
	if e != nil {
		t.Fatal(e)
	}

	args[0] = "changed"
	argsCopy := c.Args()
	argsCopy[1] = "changed"

	if !reflect.DeepEqual(c.Args(), []string{"a;b", "$HOME", "#{pane_id}", ""}) {
		t.Fatal(c.Args())
	}

	for _, name := range []string{"", "-S", "a b", "x;y", "x\ny"} {
		if _, e := NewCommand(name); !errors.Is(e, ErrInvalidArgument) {
			t.Error(name, e)
		}
	}

	if _, e := NewCommand("send-keys", "\x00"); e == nil {
		t.Fatal("NUL")
	}
}

func TestInvalidHandlesFailWithoutRunningTmux(t *testing.T) {
	s, _, argv := mockScriptServer(t)
	ctx := context.Background()
	malformed := func(id string, kind ObjectKind) handle {
		return handle{
			server: s,
			origin: fixtureIdentity(s),
			id:     id,
			kind:   kind,
			client: clientCheck{name: "", pid: 0, created: 0},
		}
	}

	cases := []struct {
		name string
		call func() error
	}{
		{"zero pane", func() error { return (Pane{}).Kill(ctx) }},
		{"zero pane info", func() error { _, e := (Pane{}).Info(ctx); return e }},
		{"zero window", func() error { return (Window{}).Kill(ctx) }},
		{"zero session", func() error { return (Session{}).Kill(ctx) }},
		{"zero window link", func() error { return (WindowLink{}).Select(ctx) }},
		{"zero client detach", func() error { return (Client{}).Detach(ctx) }},
		{"zero client message", func() error { return (Client{}).Message(ctx, "hello") }},
		{"zero client info", func() error { _, e := (Client{}).Info(ctx); return e }},
		{
			"malformed pane",
			func() error { return Pane{h: malformed("%x", ObjectKindPane)}.Kill(ctx) },
		},
		{
			"malformed window",
			func() error { return Window{h: malformed("@", ObjectKindWindow)}.Kill(ctx) },
		},
		{
			"malformed session",
			func() error { return Session{h: malformed("$01", ObjectKindSession)}.Kill(ctx) },
		},
		{
			"empty client name",
			func() error { return Client{h: malformed("", ObjectKindClient)}.Detach(ctx) },
		},
		{
			"client name with newline",
			func() error { return Client{h: malformed("/dev/pts/1\n", ObjectKindClient)}.Message(ctx, "hello") },
		},
		{
			"client name with NUL",
			func() error { _, e := Client{h: malformed("/dev/pts/1\x00", ObjectKindClient)}.Info(ctx); return e },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.call()

			var op *OperationError
			if !errors.Is(e, ErrInvalidHandle) || !errors.As(e, &op) ||
				op.Outcome.Effect != EffectNotSent {
				t.Fatalf("got %#v, want ErrInvalidHandle with effect EffectNotSent", e)
			}

			if _, err := os.Stat(argv); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("tmux ran for an invalid handle (argv log stat: %v)", err)
			}
		})
	}
}

func TestIDsAndLiteralNames(t *testing.T) {
	for _, s := range []string{"%0", "%42"} {
		if !PaneID(s).Valid() {
			t.Fatal(s)
		}
	}

	for _, s := range []string{"", "%01", "%1x", "1", "@1", "%4294967296"} {
		if PaneID(s).Valid() {
			t.Fatal(s)
		}
	}

	for _, s := range []string{"prefix.name", "a:b", "a\nb", `a\b`} {
		if sessionName(s, false) == nil {
			t.Fatal("name normalization accepted", s)
		}
	}

	if sessionName("work '$#", false) != nil {
		t.Fatal("ordinary name")
	}
}

func TestErrorRedactionAndEffects(t *testing.T) {
	secret := "secret-token-content"
	e := &CommandError{
		Command: "send-keys",
		Result:  Result{Stdout: nil, Stderr: []byte(secret), ExitCode: 0},
		Outcome: Outcome{Effect: EffectUnknown, Steps: nil, Created: nil},
		Timeout: TimeoutSourceNone,
		Err:     ErrOutputLimit,
	}

	wrapped := opError("Submit", e)
	if strings.Contains(wrapped.Error(), secret) || !errors.Is(wrapped, ErrOutputLimit) {
		t.Fatal(wrapped)
	}

	var op *OperationError
	if !errors.As(wrapped, &op) || op.Outcome.Effect != EffectUnknown {
		t.Fatal(wrapped)
	}

	if msg := (&OperationError{}).Error(); msg == "" {
		t.Fatal("zero OperationError formatted empty string")
	}

	if msg := (&OperationError{Operation: "Server.Ping"}).Error(); !strings.Contains(
		msg,
		"Server.Ping",
	) {
		t.Fatalf("OperationError with nil Err = %q, want operation name", msg)
	}
}

func TestStderrClassifiesTmuxDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		want   error
	}{
		{stderr: "no such session: $9\n", want: ErrNotFound},
		{stderr: "duplicate session: fixture\n", want: ErrAlreadyExists},
		{stderr: "error connecting to /socket (Permission denied)\n", want: os.ErrPermission},
		{stderr: "error connecting to /Permission denied (No such file or directory)\n", want: ErrNoServer},
		{stderr: "no such session", want: nil},
		{stderr: "duplicate session", want: nil},
	} {
		got := classifyStderr([]byte(tc.stderr))
		if !errors.Is(got, tc.want) {
			t.Errorf("stderr %q classified as %v, want %v", tc.stderr, got, tc.want)
		}
	}
}

func TestStartupVersionPatternMatchesStableGate(t *testing.T) {
	re := regexp.MustCompile(supportedStablePattern)
	for _, version := range []string{
		"3.5",
		"3.6",
		"3.6b",
		"3.7",
		"3.7c",
		"3.10",
		"4.0",
		"10.1b",
		"3.7-vendor",
		"03.7",
		"3.07",
	} {
		if got, want := re.MatchString(version), ParseVersion(version).AtLeast(3, 7); got != want {
			// Noncanonical numeric spellings are intentionally rejected on startup.
			if version == "03.7" || version == "3.07" {
				continue
			}

			t.Fatalf("%s: regex=%v Go=%v", version, got, want)
		}
	}
}

func TestEmptyBufferWriteIsNotSilentSuccess(t *testing.T) {
	s := localServer(t)

	name, _ := NamedBuffer("x")
	if e := s.WriteBuffer(
		context.Background(),
		name,
		nil,
	); !errors.Is(e, ErrUnsupported) ||
		outcomeOf(e).Effect != EffectNotSent {
		t.Fatal(e)
	}
}

func TestConfigRootOptionsValidation(t *testing.T) {
	dir := t.TempDir()
	baseCfg := Config{
		Binary:           "/bin/sh",
		SocketPath:       "",
		SocketName:       "test-sock",
		ConfigFile:       "",
		Env:              []string{},
		Dir:              dir,
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 0, Concurrent: 0},
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         LogLevelNone,
		LoginShell:       false,
	}

	validCfg := baseCfg
	validCfg.UTF8 = UTF8Omit
	validCfg.Colors256 = true
	validCfg.LoginShell = true
	validCfg.LogLevel = LogLevelDebug
	features := []string{"256", "RGB", "bidi"}
	validCfg.TerminalFeatures = features

	s, err := New(validCfg)
	if err != nil {
		t.Fatalf("expected valid config to succeed, got %v", err)
	}

	features[0] = "mutated"

	if s.config.TerminalFeatures[0] == "mutated" {
		t.Fatal("expected TerminalFeatures slice to be copied, but was mutated")
	}

	badUTF8 := baseCfg
	badUTF8.UTF8 = UTF8Mode(99)

	if _, err := New(badUTF8); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for bad UTF8Mode, got %v", err)
	}

	badLog := baseCfg
	badLog.LogLevel = LogLevel(99)

	if _, err := New(badLog); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for bad LogLevel, got %v", err)
	}

	for _, badFeature := range [][]string{
		{""},
		{" "},
		{"RGB 256"},
		{"has,comma"},
		{"has\x00nul"},
		{"has\nnewline"},
	} {
		badFeatCfg := baseCfg
		badFeatCfg.TerminalFeatures = badFeature

		if _, err := New(badFeatCfg); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf(
				"expected ErrInvalidArgument for bad TerminalFeatures %v, got %v",
				badFeature,
				err,
			)
		}
	}
}

func TestBaseArgsRootFlags(t *testing.T) {
	dir := t.TempDir()

	s, err := New(Config{
		Binary:           "/bin/sh",
		SocketPath:       "",
		SocketName:       "custom",
		ConfigFile:       "/path/to/tmux.conf",
		Env:              []string{},
		Dir:              dir,
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 0, Concurrent: 0},
		UTF8:             UTF8Force,
		Colors256:        true,
		TerminalFeatures: []string{"256", "RGB"},
		LogLevel:         LogLevelDebug,
		LoginShell:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	argsNoStart := s.baseArgs(false)

	expectedNoStart := []string{
		"-u",
		"-2",
		"-l",
		"-vv",
		"-T", "256,RGB",
		"-N",
		"-L", "custom",
		"-f", "/path/to/tmux.conf",
	}
	if !reflect.DeepEqual(argsNoStart, expectedNoStart) {
		t.Errorf("baseArgs(false) mismatch:\ngot:  %v\nwant: %v", argsNoStart, expectedNoStart)
	}

	argsStart := s.baseArgs(true)
	if slices.Contains(argsStart, "-N") {
		t.Errorf("expected baseArgs(true) to omit -N, got %v", argsStart)
	}

	sOmit, err := New(Config{
		Binary:           "/bin/sh",
		SocketPath:       filepath.Join(dir, "sock"),
		SocketName:       "",
		ConfigFile:       "",
		Env:              []string{},
		Dir:              dir,
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 0, Concurrent: 0},
		UTF8:             UTF8Omit,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         LogLevelVerbose,
		LoginShell:       false,
	})
	if err != nil {
		t.Fatal(err)
	}

	argsOmit := sOmit.baseArgs(false)
	if slices.Contains(argsOmit, "-u") {
		t.Errorf("expected baseArgs to omit -u when UTF8Omit, got %v", argsOmit)
	}

	if !slices.Contains(argsOmit, "-v") {
		t.Errorf("expected baseArgs to contain -v for LogLevelVerbose, got %v", argsOmit)
	}
}
