package tmux

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParseCommandLine_Standard(t *testing.T) {
	parsed, err := ParseCommandLine(
		[]string{
			"-S",
			"/tmp/custom.sock",
			"-f",
			"/etc/tmux.conf",
			"new-session",
			"-d",
			"-s",
			"my-session",
		},
	)
	if err != nil {
		t.Fatalf("ParseCommandLine failed: %v", err)
	}

	if parsed.Config.SocketPath != "/tmp/custom.sock" {
		t.Errorf("expected SocketPath /tmp/custom.sock, got %q", parsed.Config.SocketPath)
	}

	if parsed.Config.ConfigFile != "/etc/tmux.conf" {
		t.Errorf("expected ConfigFile /etc/tmux.conf, got %q", parsed.Config.ConfigFile)
	}

	if parsed.Action != CommandLineActionCommand {
		t.Errorf("expected CommandLineActionCommand, got %v", parsed.Action)
	}

	cmd, ok := parsed.Command()
	if !ok || cmd.Name() != "new-session" {
		t.Fatalf("expected single command new-session, got %v, ok=%v", cmd.Name(), ok)
	}

	expectedArgs := []string{"-d", "-s", "my-session"}
	if !reflect.DeepEqual(cmd.Args(), expectedArgs) {
		t.Errorf("expected args %v, got %v", expectedArgs, cmd.Args())
	}
}

func TestParseCommandLine_Attached(t *testing.T) {
	parsed2, err := ParseCommandLine([]string{"-Lwork", "list-panes"})
	if err != nil {
		t.Fatalf("ParseCommandLine failed: %v", err)
	}

	if parsed2.Config.SocketName != "work" {
		t.Errorf("expected SocketName work, got %q", parsed2.Config.SocketName)
	}

	cmd2, ok := parsed2.Command()
	if !ok || cmd2.Name() != "list-panes" {
		t.Fatalf("expected command list-panes, got %v, ok=%v", cmd2.Name(), ok)
	}
}

func TestParseCommandLineAttachedSocketPathBytes(test *testing.T) {
	parsed, err := ParseCommandLine([]string{"-S/\x80"})
	if err != nil {
		test.Fatal(err)
	}

	if parsed.Config.SocketPath != "/\x80" {
		test.Fatalf("socket path = %q, want %q", parsed.Config.SocketPath, "/\x80")
	}
}

func TestParseCommandLine_FlagsOnly(t *testing.T) {
	parsedFlagsOnly, err := ParseCommandLine([]string{"-u", "-v"})
	if err != nil {
		t.Fatalf("expected flags-only to succeed, got %v", err)
	}

	if parsedFlagsOnly.Action != CommandLineActionDefault {
		t.Errorf("expected CommandLineActionDefault, got %v", parsedFlagsOnly.Action)
	}

	if parsedFlagsOnly.Config.UTF8 != UTF8Force {
		t.Errorf("expected UTF8Force, got %v", parsedFlagsOnly.Config.UTF8)
	}

	if parsedFlagsOnly.Config.LogLevel != LogLevelVerbose {
		t.Errorf("expected LogLevelVerbose, got %v", parsedFlagsOnly.Config.LogLevel)
	}

	if _, ok := parsedFlagsOnly.Command(); ok {
		t.Error("expected Command() to return false on CommandLineActionDefault")
	}
}

func TestParseCommandLine_ShellAndForeground(t *testing.T) {
	parsedShell, err := ParseCommandLine([]string{"-c", "echo hello"})
	if err != nil {
		t.Fatalf("ParseCommandLine -c failed: %v", err)
	}

	if parsedShell.Action != CommandLineActionShell || parsedShell.ShellCommand != "echo hello" {
		t.Errorf(
			"expected CommandLineActionShell with 'echo hello', got action=%v, cmd=%q",
			parsedShell.Action,
			parsedShell.ShellCommand,
		)
	}

	parsedFg, err := ParseCommandLine([]string{"-D"})
	if err != nil {
		t.Fatalf("ParseCommandLine -D failed: %v", err)
	}

	if parsedFg.Action != CommandLineActionForeground {
		t.Errorf("expected CommandLineActionForeground, got %v", parsedFg.Action)
	}
}

func TestParseCommandLine_HelpAndVersion(t *testing.T) {
	parsedHelp, err := ParseCommandLine([]string{"-h"})
	if err != nil || parsedHelp.Action != CommandLineActionHelp {
		t.Errorf("expected CommandLineActionHelp, got %v, err=%v", parsedHelp.Action, err)
	}

	parsedVer, err := ParseCommandLine([]string{"-V"})
	if err != nil || parsedVer.Action != CommandLineActionVersion {
		t.Errorf("expected CommandLineActionVersion, got %v, err=%v", parsedVer.Action, err)
	}

	// -h and -V take precedence over -C
	parsedHelpControl, err := ParseCommandLine([]string{"-C", "-h"})
	if err != nil || parsedHelpControl.Action != CommandLineActionHelp {
		t.Errorf(
			"expected CommandLineActionHelp with -C -h, got %v, err=%v",
			parsedHelpControl.Action,
			err,
		)
	}

	parsedVerControl, err := ParseCommandLine([]string{"-C", "-V"})
	if err != nil || parsedVerControl.Action != CommandLineActionVersion {
		t.Errorf(
			"expected CommandLineActionVersion with -C -V, got %v, err=%v",
			parsedVerControl.Action,
			err,
		)
	}
}

func TestParseCommandLine_BundledAndFeatures(t *testing.T) {
	parsedBundle, err := ParseCommandLine([]string{"-2ulvvN"})
	if err != nil {
		t.Fatalf("ParseCommandLine bundled flags failed: %v", err)
	}

	if !parsedBundle.Config.Colors256 {
		t.Error("expected Colors256=true")
	}

	if parsedBundle.Config.UTF8 != UTF8Force {
		t.Errorf("expected UTF8Force, got %v", parsedBundle.Config.UTF8)
	}

	if !parsedBundle.Config.LoginShell {
		t.Error("expected LoginShell=true")
	}

	if parsedBundle.Config.LogLevel != LogLevelDebug {
		t.Errorf("expected LogLevelDebug, got %v", parsedBundle.Config.LogLevel)
	}

	if parsedBundle.StartPolicy != StartPolicyExistingOnly {
		t.Errorf("expected StartPolicyExistingOnly, got %v", parsedBundle.StartPolicy)
	}

	parsedFeat, err := ParseCommandLine([]string{"-T", "256,RGB", "list-windows"})
	if err != nil {
		t.Fatalf("ParseCommandLine -T failed: %v", err)
	}

	if !reflect.DeepEqual(parsedFeat.Config.TerminalFeatures, []string{"256", "RGB"}) {
		t.Errorf("expected TerminalFeatures [256 RGB], got %v", parsedFeat.Config.TerminalFeatures)
	}
}

func TestParseCommandLine_ControlModes(t *testing.T) {
	parsedC, err := ParseCommandLine([]string{"-C"})
	if err != nil || parsedC.Action != CommandLineActionControl || parsedC.ControlNoEcho {
		t.Errorf(
			"expected CommandLineActionControl with ControlNoEcho=false, got %+v, err=%v",
			parsedC,
			err,
		)
	}

	parsedCC, err := ParseCommandLine([]string{"-CC"})
	if err != nil || parsedCC.Action != CommandLineActionControl || !parsedCC.ControlNoEcho {
		t.Errorf(
			"expected CommandLineActionControl with ControlNoEcho=true, got %+v, err=%v",
			parsedCC,
			err,
		)
	}
}

func TestParseCommandLine_CommandSequence(t *testing.T) {
	parsedSeq, err := ParseCommandLine([]string{"new-session", "-d", ";", "split-window", "-h"})
	if err != nil {
		t.Fatalf("ParseCommandLine sequence failed: %v", err)
	}

	if parsedSeq.Action != CommandLineActionCommand {
		t.Errorf("expected CommandLineActionCommand, got %v", parsedSeq.Action)
	}

	if len(parsedSeq.Commands.Commands()) != 2 {
		t.Fatalf("expected 2 commands in sequence, got %d", len(parsedSeq.Commands.Commands()))
	}
}

func TestParseCommandLine_Errors(t *testing.T) {
	if _, err := ParseCommandLine([]string{"-X"}); err == nil {
		t.Fatal("expected error on unknown flag -X")
	}

	if _, err := ParseCommandLine([]string{"--help"}); err == nil {
		t.Fatal("expected error on non-native flag --help")
	}

	if _, err := ParseCommandLine([]string{"-S"}); err == nil {
		t.Fatal("expected error on -S without argument")
	}

	if _, err := ParseCommandLine([]string{"-L", ""}); err == nil {
		t.Fatal("expected error on -L with empty argument")
	}

	if _, err := ParseCommandLine([]string{"-S", ""}); err == nil {
		t.Fatal("expected error on -S with empty argument")
	}

	if _, err := ParseCommandLine([]string{"-D", "list-panes"}); err == nil {
		t.Fatal("expected error for command args passed to -D")
	}

	if _, err := ParseCommandLine([]string{"-c", "echo", "list-panes"}); err == nil {
		t.Fatal("expected error for command args passed to -c")
	}

	if _, err := ParseCommandLine([]string{"-D", "-C"}); err == nil {
		t.Fatal("expected error for -D and -C together")
	}

	if _, err := ParseCommandLine([]string{"-c", "echo", "-C"}); err == nil {
		t.Fatal("expected error for -c and -C together")
	}

	if _, err := ParseCommandLine([]string{";"}); err == nil {
		t.Fatal("expected error on semicolon-only args")
	}

	if _, err := ParseCommandLine([]string{";", ";"}); err == nil {
		t.Fatal("expected error on consecutive semicolons only")
	}
}

func TestParseSequence(t *testing.T) {
	raw := "set-option -g status on ; display-message -p 'ready'"

	seq, err := ParseSequence(raw)
	if err != nil {
		t.Fatalf("ParseSequence failed: %v", err)
	}

	cmds := seq.Commands()
	if len(cmds) != 2 {
		t.Fatalf("expected 2 commands, got %d", len(cmds))
	}

	if cmds[0].Name() != "set-option" ||
		!reflect.DeepEqual(cmds[0].Args(), []string{"-g", "status", "on"}) {
		t.Errorf("cmd 0 unexpected: %+v", cmds[0])
	}

	if cmds[1].Name() != "display-message" ||
		!reflect.DeepEqual(cmds[1].Args(), []string{"-p", "ready"}) {
		t.Errorf("cmd 1 unexpected: %+v", cmds[1])
	}

	for _, tc := range []struct {
		input string
		want  []string
	}{
		{`display-message -p a\;b`, []string{"-p", "a;b"}},
		{`display-message -p x # comment ; ignored`, []string{"-p", "x"}},
	} {
		seq, err := ParseSequence(tc.input)
		if err != nil {
			t.Fatalf("ParseSequence(%q): %v", tc.input, err)
		}

		cmds := seq.Commands()
		if len(cmds) != 1 || cmds[0].Name() != "display-message" ||
			!reflect.DeepEqual(cmds[0].Args(), tc.want) {
			t.Errorf(
				"ParseSequence(%q) = %+v; want one display-message with %v",
				tc.input,
				cmds,
				tc.want,
			)
		}
	}
}

func TestParseSequencePreservesTrailingNonASCIIWhitespace(test *testing.T) {
	sequence, err := ParseSequence("set-option -g @value a\u00a0")
	if err != nil {
		test.Fatal(err)
	}

	commands := sequence.Commands()
	if len(commands) != 1 {
		test.Fatalf("commands = %v, want one set-option", commands)
	}

	want := []string{"-g", "@value", "a\u00a0"}
	if commands[0].Name() != "set-option" || !slices.Equal(commands[0].Args(), want) {
		test.Fatalf(
			"command = %s %q, want set-option %q",
			commands[0].Name(),
			commands[0].Args(),
			want,
		)
	}
}

func TestSequenceCopies(t *testing.T) {
	c, _ := NewCommand("display-message", "one")

	seq, e := Sequence(c)
	if e != nil {
		t.Fatal(e)
	}

	commands := seq.Commands()
	commands[0], _ = NewCommand("kill-server")

	if seq.Commands()[0].Name() != "display-message" {
		t.Fatal("mutable sequence")
	}
}

func TestDiscoverSockets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMUX_TMPDIR", dir)

	sockets, err := DiscoverSockets()
	if err != nil {
		t.Fatalf("DiscoverSockets failed: %v", err)
	}

	if sockets == nil {
		t.Fatal("expected non-nil sockets slice")
	}

	servers, err := DiscoverServers(Config{
		Binary:           "tmux",
		SocketPath:       "",
		SocketName:       "",
		ConfigFile:       "",
		Env:              nil,
		Dir:              "",
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 0, Concurrent: 0},
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         LogLevelNone,
		LoginShell:       false,
	})
	if err != nil {
		t.Fatalf("DiscoverServers failed: %v", err)
	}

	if servers == nil {
		t.Fatal("expected non-nil servers slice")
	}

	if len(servers) != len(sockets) {
		t.Fatalf("expected len(servers) == len(sockets) (%d != %d)", len(servers), len(sockets))
	}
}

func TestDiscoveryStartsNoClientForAStaleSocket(t *testing.T) {
	//nolint:usetesting // Unix domain socket path length limits on Darwin (104 bytes) require short paths in /tmp.
	dir, err := os.MkdirTemp("/tmp", "tg-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)

	socketDir := filepath.Join(dir, "tmux-"+strconv.Itoa(os.Getuid()))
	if err := os.Mkdir(socketDir, 0o700); err != nil {
		t.Fatal(err)
	}

	stale := filepath.Join(socketDir, "stale")

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}

	listener.SetUnlinkOnClose(false)

	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	invocations := filepath.Join(dir, "invocations")
	binary := filepath.Join(dir, "fake-tmux")

	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '" + invocations + "'\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(binary, 0o700); err != nil {
		t.Fatal(err)
	}

	servers, err := DiscoverServers(Config{
		Binary:           binary,
		SocketPath:       "",
		SocketName:       "",
		ConfigFile:       "",
		Env:              nil,
		Dir:              "",
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 0, Concurrent: 0},
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         LogLevelNone,
		LoginShell:       false,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, server := range servers {
		if server.Endpoint().SocketPath == stale {
			t.Fatal("stale socket discovered as a server")
		}
	}

	logged, err := os.ReadFile(invocations)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if strings.Contains(string(logged), stale) {
		t.Fatalf("discovery started a tmux client for the stale socket:\n%s", logged)
	}
}

func TestSocketDirsUsesConfigEnvAndDir(t *testing.T) {
	base := t.TempDir()
	uidDir := "tmux-" + strconv.Itoa(os.Getuid())

	t.Setenv("TMUX_TMPDIR", filepath.Join(base, "host-env"))

	dirs, err := socketDirs(Config{
		Dir: base,
		Env: []string{"TMUX_TMPDIR=rel-tmp"},
	})
	if err != nil {
		t.Fatalf("socketDirs: %v", err)
	}

	want := []string{filepath.Join(base, "rel-tmp", uidDir)}
	if !slices.Equal(dirs, want) {
		t.Fatalf("socketDirs = %q, want %q", dirs, want)
	}
}

func TestPrepareAttachTargetValidation(t *testing.T) {
	s := localServer(t)

	streams := Streams{
		In:  os.Stdin,
		Out: os.Stdout,
		Err: os.Stderr,
	}

	_, err := s.PrepareAttachTarget(
		t.Context(),
		"dev",
		streams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachNone,
			Dir:                 "",
			Flags:               nil,
		},
	)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for non-terminal streams, got: %v", err)
	}

	if _, err := s.PrepareAttachTarget(
		t.Context(),
		"bad\x00target",
		streams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachNone,
			Dir:                 "",
			Flags:               nil,
		},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for target with NUL, got: %v", err)
	}
}

func FuzzParseSequence(f *testing.F) {
	seeds := []string{
		`new-session -d -s work ; split-window -h ; select-pane -t 1`,
		`send-keys "echo 'hello; world'" \; display-message "done; finished"`,
		`set-option @opt "val;with;semis" ; run-shell 'bash -c "exit 0"'`,
		`display-message "a" ; display-message "b" ; display-message "c"`,
		``,
		`; ; ;`,
		`"unterminated quote ; split-window`,
		`split-window -v -p 50 "top"`,
		`set -g status on ; set -g mouse on`,
		`bind-key C-a send-prefix ; unbind-key C-b`,
	}

	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 4096 || strings.IndexByte(s, 0) >= 0 {
			return
		}

		seq, err := ParseSequence(s)
		if err == nil {
			for i, cmd := range seq.Commands() {
				if !cmd.Valid() {
					t.Fatalf("ParseSequence produced invalid command at index %d: %+v", i, cmd)
				}
			}
		}
	})
}

func TestRunWithValidation(t *testing.T) {
	s := localServer(t)

	badCmd := Command{name: "invalid name with space", args: nil}
	if _, err := s.RunWith(
		t.Context(),
		badCmd,
		RunOptions{Start: StartPolicyAllowStart, Input: nil},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid command, got %v", err)
	}

	validCmd, _ := NewCommand("display-message", "hello")
	if _, err := s.RunWith(
		t.Context(),
		validCmd,
		RunOptions{Start: StartPolicy(99), Input: nil},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid StartPolicy, got %v", err)
	}
}

func TestRunSequenceWithValidation(t *testing.T) {
	s := localServer(t)

	emptySeq := CommandSequence{commands: nil}

	res, err := s.RunSequenceWith(
		t.Context(),
		emptySeq,
		RunOptions{Start: StartPolicyAllowStart, Input: nil},
	)
	if err != nil {
		t.Fatalf("expected empty sequence to succeed, got %v", err)
	}

	if len(res.Stdout) != 0 || res.ExitCode != -1 {
		t.Errorf("unexpected result for empty sequence: %+v", res)
	}

	cmd, _ := NewCommand("display-message", "hello")

	seq, _ := Sequence(cmd)
	if _, err := s.RunSequenceWith(
		t.Context(),
		seq,
		RunOptions{Start: StartPolicy(99), Input: nil},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid StartPolicy, got %v", err)
	}
}

func TestControlModeUpfrontRejection(t *testing.T) {
	s := localServer(t)
	s.conn = &Connection{server: s}

	cmd, _ := NewCommand("display-message", "hello")
	if _, err := s.Run(t.Context(), cmd); !errors.Is(err, ErrTransportUnsupported) {
		t.Fatalf("expected ErrTransportUnsupported for Run on control server, got %v", err)
	}

	if _, err := s.RunWith(
		t.Context(),
		cmd,
		RunOptions{Start: StartPolicyAllowStart, Input: nil},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf("expected ErrTransportUnsupported for RunWith on control server, got %v", err)
	}

	seq, _ := Sequence(cmd)
	if _, err := s.RunSequence(t.Context(), seq); !errors.Is(err, ErrTransportUnsupported) {
		t.Fatalf("expected ErrTransportUnsupported for RunSequence on control server, got %v", err)
	}

	emptySeq := CommandSequence{commands: nil}
	if _, err := s.RunSequence(t.Context(), emptySeq); !errors.Is(err, ErrTransportUnsupported) {
		t.Fatalf(
			"expected ErrTransportUnsupported for empty RunSequence on control server, got %v",
			err,
		)
	}

	if _, err := s.RunSequenceWith(
		t.Context(),
		emptySeq,
		RunOptions{Start: StartPolicyAllowStart, Input: nil},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for empty RunSequenceWith on control server, got %v",
			err,
		)
	}

	if _, err := s.SourceText(
		t.Context(),
		"set -g status off",
		SourceOptions{QuietMissing: false, ParseOnly: false, Verbose: false},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf("expected ErrTransportUnsupported for SourceText on control server, got %v", err)
	}
}

func TestSourceTextValidation(t *testing.T) {
	s := localServer(t)

	if _, err := s.SourceText(
		t.Context(),
		"invalid\x00text",
		SourceOptions{QuietMissing: false, ParseOnly: false, Verbose: false},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for SourceText with NUL, got %v", err)
	}

	sLimits, err := New(Config{
		Binary:           "/bin/sh",
		SocketPath:       filepath.Join(t.TempDir(), "s"),
		SocketName:       "",
		ConfigFile:       "",
		Env:              []string{},
		Dir:              t.TempDir(),
		Limits:           Limits{CommandTimeout: 0, OutputBytes: 0, InputBytes: 64, Concurrent: 0},
		UTF8:             UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         LogLevelNone,
		LoginShell:       false,
	})
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	if _, err := sLimits.SourceText(
		t.Context(),
		strings.Repeat("x", 128),
		SourceOptions{QuietMissing: false, ParseOnly: false, Verbose: false},
	); !errors.Is(
		err,
		ErrInputLimit,
	) {
		t.Fatalf("expected ErrInputLimit for SourceText with oversized text, got %v", err)
	}
}

func TestPrepareControlModeRejection(t *testing.T) {
	sControl := localServer(t)
	sControl.conn = &Connection{server: sControl}

	cmd, _ := NewCommand("display-message", "hello")
	seq, _ := Sequence(cmd)
	streams := Streams{In: nil, Out: nil, Err: nil}
	termStreams := Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

	if _, err := sControl.PrepareCommand(
		t.Context(),
		cmd,
		streams,
		CommandOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareCommand on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareSequence(
		t.Context(),
		seq,
		streams,
		CommandOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareSequence on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareTerminal(
		t.Context(),
		cmd,
		termStreams,
		TerminalOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareTerminal on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareTerminalSequence(
		t.Context(),
		seq,
		termStreams,
		TerminalOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareTerminalSequence on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareDefaultTerminal(
		t.Context(),
		termStreams,
		TerminalOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareDefaultTerminal on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareForegroundServer(
		t.Context(),
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareForegroundServer on control server, got %v",
			err,
		)
	}

	if _, err := sControl.PrepareRootShell(
		t.Context(),
		"echo hi",
		streams,
		RootShellOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf(
			"expected ErrTransportUnsupported for PrepareRootShell on control server, got %v",
			err,
		)
	}

	if _, err := sControl.RunRootShell(
		t.Context(),
		"echo hi",
		RootShellOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrTransportUnsupported,
	) {
		t.Fatalf("expected ErrTransportUnsupported for RunRootShell on control server, got %v", err)
	}
}

func TestPrepareCommandAndSequenceValidation(t *testing.T) {
	s := localServer(t)
	cmd, _ := NewCommand("display-message", "hello")
	streams := Streams{In: nil, Out: nil, Err: nil}
	termStreams := Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

	prepCmd, err := s.PrepareCommand(
		t.Context(),
		cmd,
		streams,
		CommandOptions{Start: StartPolicyAllowStart},
	)
	if err != nil {
		t.Fatalf("PrepareCommand failed for valid command: %v", err)
	}

	if prepCmd == nil || prepCmd.Process != nil {
		t.Fatal("expected non-nil unstarted exec.Cmd")
	}

	badCmd := Command{name: "invalid command", args: nil}
	if _, err := s.PrepareCommand(
		t.Context(),
		badCmd,
		streams,
		CommandOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid command, got %v", err)
	}

	emptySeq := CommandSequence{commands: nil}
	if _, err := s.PrepareSequence(
		t.Context(),
		emptySeq,
		streams,
		CommandOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for empty sequence, got %v", err)
	}

	if _, err := s.PrepareTerminalSequence(
		t.Context(),
		emptySeq,
		termStreams,
		TerminalOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for empty terminal sequence, got %v", err)
	}
}

func TestPrepareStartPolicyValidation(t *testing.T) {
	s := localServer(t)
	cmd, _ := NewCommand("display-message", "hello")
	seq, _ := Sequence(cmd)
	streams := Streams{In: nil, Out: nil, Err: nil}
	termStreams := Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

	if _, err := s.PrepareCommand(
		t.Context(),
		cmd,
		streams,
		CommandOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareCommand, got %v",
			err,
		)
	}

	if _, err := s.PrepareSequence(
		t.Context(),
		seq,
		streams,
		CommandOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareSequence, got %v",
			err,
		)
	}

	if _, err := s.PrepareTerminal(
		t.Context(),
		cmd,
		termStreams,
		TerminalOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareTerminal, got %v",
			err,
		)
	}

	if _, err := s.PrepareTerminalSequence(
		t.Context(),
		seq,
		termStreams,
		TerminalOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareTerminalSequence, got %v",
			err,
		)
	}

	if _, err := s.PrepareDefaultTerminal(
		t.Context(),
		termStreams,
		TerminalOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareDefaultTerminal, got %v",
			err,
		)
	}

	prepExisting, err := s.PrepareCommand(
		t.Context(),
		cmd,
		streams,
		CommandOptions{Start: StartPolicyExistingOnly},
	)
	if err != nil {
		t.Fatalf("PrepareCommand failed: %v", err)
	}

	if !slices.Contains(prepExisting.Args, "-N") {
		t.Errorf(
			"expected -N in PrepareCommand args for StartPolicyExistingOnly, got %v",
			prepExisting.Args,
		)
	}
}

func TestPrepareForegroundValidation(t *testing.T) {
	s := localServer(t)

	fgCmd, err := s.PrepareForegroundServer(t.Context())
	if err != nil {
		t.Fatalf("PrepareForegroundServer failed: %v", err)
	}

	if !slices.Contains(fgCmd.Args, "-D") {
		t.Fatalf("expected -D flag in PrepareForegroundServer args, got %v", fgCmd.Args)
	}
}

func TestPrepareRootShellValidation(t *testing.T) {
	s := localServer(t)
	streams := Streams{In: nil, Out: nil, Err: nil}

	shCmd, err := s.PrepareRootShell(
		t.Context(),
		"echo root",
		streams,
		RootShellOptions{Start: StartPolicyAllowStart},
	)
	if err != nil {
		t.Fatalf("PrepareRootShell failed: %v", err)
	}

	foundC := false

	for i, arg := range shCmd.Args {
		if arg == "-c" && i+1 < len(shCmd.Args) && shCmd.Args[i+1] == "echo root" {
			foundC = true
			break
		}
	}

	if !foundC {
		t.Fatalf("expected -c 'echo root' in PrepareRootShell args, got %v", shCmd.Args)
	}

	if _, err := s.PrepareRootShell(
		t.Context(),
		"bad\x00cmd",
		streams,
		RootShellOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for PrepareRootShell with NUL, got %v", err)
	}

	if _, err := s.PrepareRootShell(
		t.Context(),
		"echo hi",
		streams,
		RootShellOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf(
			"expected ErrInvalidArgument for invalid StartPolicy on PrepareRootShell, got %v",
			err,
		)
	}

	shExisting, err := s.PrepareRootShell(
		t.Context(),
		"echo hi",
		streams,
		RootShellOptions{Start: StartPolicyExistingOnly},
	)
	if err != nil {
		t.Fatalf("PrepareRootShell failed: %v", err)
	}

	if !slices.Contains(shExisting.Args, "-N") {
		t.Errorf(
			"expected -N in PrepareRootShell args for StartPolicyExistingOnly, got %v",
			shExisting.Args,
		)
	}
}

func TestRunRootShellValidation(t *testing.T) {
	s := localServer(t)

	if _, err := s.RunRootShell(
		t.Context(),
		"bad\x00cmd",
		RootShellOptions{Start: StartPolicyAllowStart},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for RunRootShell with NUL, got %v", err)
	}

	if _, err := s.RunRootShell(
		t.Context(),
		"echo hi",
		RootShellOptions{Start: StartPolicy(99)},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid StartPolicy on RunRootShell, got %v", err)
	}
}

func TestAttachOptionsValidation(t *testing.T) {
	s := localServer(t)
	termStreams := Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}

	if _, err := s.PrepareAttachTarget(
		t.Context(),
		"dev",
		termStreams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachMode(99),
			Dir:                 "",
			Flags:               nil,
		},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid DetachMode, got %v", err)
	}

	if _, err := s.PrepareAttachTarget(
		t.Context(),
		"dev",
		termStreams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachNone,
			Dir:                 "bad\x00dir",
			Flags:               nil,
		},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid Dir, got %v", err)
	}

	if _, err := s.PrepareAttachTarget(
		t.Context(),
		"dev",
		termStreams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachNone,
			Dir:                 "",
			Flags:               []ClientFlag{ClientFlag("unknown")},
		},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid ClientFlag, got %v", err)
	}

	if _, err := s.PrepareAttach(
		t.Context(),
		SessionID("invalid session"),
		termStreams,
		AttachOptions{
			ReadOnly:            false,
			PreserveEnvironment: false,
			Detach:              DetachNone,
			Dir:                 "",
			Flags:               nil,
		},
	); !errors.Is(
		err,
		ErrInvalidArgument,
	) {
		t.Fatalf("expected ErrInvalidArgument for invalid SessionID, got %v", err)
	}
}

func TestAttachArgsFlagEmission(t *testing.T) {
	args, err := attachArgs("test-session", AttachOptions{
		ReadOnly:            true,
		PreserveEnvironment: true,
		Detach:              DetachParentSignal,
		Dir:                 "/tmp",
		Flags:               []ClientFlag{ClientReadOnly, ClientIgnoreSize},
	})
	if err != nil {
		t.Fatalf("attachArgs failed: %v", err)
	}

	if !slices.Contains(args, "-x") || !slices.Contains(args, "-r") ||
		!slices.Contains(args, "-E") ||
		!slices.Contains(args, "-c") ||
		!slices.Contains(args, "-f") {
		t.Fatalf("attachArgs missing expected flags: %v", args)
	}

	emptyTargetArgs, err := attachArgs("", AttachOptions{
		ReadOnly:            false,
		PreserveEnvironment: false,
		Detach:              DetachOtherClients,
		Dir:                 "",
		Flags:               nil,
	})
	if err != nil {
		t.Fatalf("attachArgs with empty target failed: %v", err)
	}

	if slices.Contains(emptyTargetArgs, "-t") {
		t.Fatalf("expected no -t in attachArgs for empty target, got %v", emptyTargetArgs)
	}

	if !slices.Contains(emptyTargetArgs, "-d") {
		t.Fatalf("expected -d in attachArgs for DetachOtherClients, got %v", emptyTargetArgs)
	}
}

func TestNativeEscapedSemicolon(t *testing.T) {
	p, err := ParseCommandLine([]string{"display-message", "-p", `\;`})
	if err != nil {
		t.Fatal(err)
	}

	cmds := p.Commands.Commands()
	if len(cmds) != 1 || !reflect.DeepEqual(cmds[0].Args(), []string{"-p", ";"}) {
		t.Fatalf("literal semicolon was consumed as a separator: %+v", cmds)
	}
}

func TestNativeTrailingSemicolon(t *testing.T) {
	p, err := ParseCommandLine(
		[]string{"display-message", "-p", "first;", "display-message", "-p", "second"},
	)
	if err != nil {
		t.Fatal(err)
	}

	cmds := p.Commands.Commands()
	if len(cmds) != 2 {
		t.Fatalf("native trailing separator did not split commands: %+v", cmds)
	}
}

func TestNilServerMethods(t *testing.T) {
	var s *Server

	c, _ := NewCommand("display-message", "test")
	seq, _ := Sequence(c)

	cases := []struct {
		name string
		run  func() error
	}{
		{"Run", func() error { _, e := s.Run(context.Background(), c); return e }},
		{"RunWith", func() error {
			_, e := s.RunWith(
				context.Background(),
				c,
				RunOptions{Start: StartPolicyAllowStart, Input: nil},
			)

			return e
		}},
		{
			"RunSequence",
			func() error { _, e := s.RunSequence(context.Background(), seq); return e },
		},
		{"RunSequenceWith", func() error {
			_, e := s.RunSequenceWith(
				context.Background(),
				seq,
				RunOptions{Start: StartPolicyAllowStart, Input: nil},
			)

			return e
		}},
		{"SourceText", func() error {
			_, e := s.SourceText(
				context.Background(),
				"",
				SourceOptions{QuietMissing: false, ParseOnly: false, Verbose: false},
			)

			return e
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("panicked instead of returning ErrInvalidHandle: %v", p)
				}
			}()

			if err := tc.run(); err == nil {
				t.Error("expected invalid-handle error")
			}
		})
	}
}
