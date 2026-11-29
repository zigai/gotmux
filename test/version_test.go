//go:build integration

package test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zigai/gotmux/tmux"
)

func validIdentity(id tmux.ServerIdentity) bool {
	return id.PID > 0 && !id.Started.IsZero() && id.ReportedSocket != ""
}

func TestCapabilities(t *testing.T) {
	server, _, ctx := apiFixture(t)

	caps, err := server.Capabilities(ctx)
	if err != nil {
		t.Fatalf("server.Capabilities failed: %v", err)
	}

	if !validIdentity(caps.Identity) {
		t.Errorf("expected caps.Identity to be valid, got %+v", caps.Identity)
	}

	if !supportedDaemonVersion(caps.Version) {
		t.Errorf("expected caps.Version to be supported, got %v", caps.Version)
	}

	for _, cmd := range []string{"new-session", "list-panes", "split-window"} {
		if !caps.HasCommand(cmd) {
			t.Errorf("expected caps.HasCommand(%q) to be true", cmd)
		}
	}

	if caps.HasCommand("nonexistent-cmd-foo") {
		t.Errorf("expected caps.HasCommand(%q) to be false", "nonexistent-cmd-foo")
	}

	if len(caps.Commands) == 0 {
		t.Fatal("expected caps.Commands to be non-empty")
	}

	if !slices.IsSorted(caps.Commands) {
		t.Errorf("expected caps.Commands to be sorted")
	}

	ver, err := server.Version(ctx)
	if err != nil {
		t.Fatalf("server.Version failed: %v", err)
	}

	if !supportedDaemonVersion(ver) {
		t.Errorf("expected server.Version to be supported, got %v", ver)
	}

	if ver.String() == "" {
		t.Errorf("expected non-empty ver.String()")
	}
}

func TestParseVersionForms(t *testing.T) {
	for _, tc := range []struct {
		raw           string
		want          tmux.Version
		atLeast36     bool
		atLeast37     bool
		wantRendering string
	}{
		{
			"tmux 3.6a",
			tmux.Version{Raw: "tmux 3.6a", Major: 3, Minor: 6, Patch: "a", Suffix: "", Recognized: true},
			true, false, "tmux 3.6a",
		},
		{
			"3.6",
			tmux.Version{Raw: "3.6", Major: 3, Minor: 6, Patch: "", Suffix: "", Recognized: true},
			true, false, "3.6",
		},
		{
			"3.6-rc1",
			tmux.Version{Raw: "3.6-rc1", Major: 3, Minor: 6, Patch: "", Suffix: "-rc1", Recognized: false},
			true, false, "3.6-rc1",
		},
		{
			"tmux openbsd-6.9",
			tmux.Version{
				Raw:        "tmux openbsd-6.9",
				Major:      0,
				Minor:      0,
				Patch:      "",
				Suffix:     "openbsd-6.9",
				Recognized: false,
			},
			false, false, "tmux openbsd-6.9",
		},
	} {
		got := tmux.ParseVersion(tc.raw)
		if got != tc.want || got.String() != tc.wantRendering {
			t.Errorf(
				"ParseVersion(%q) = %+v (String %q), want %+v (String %q)",
				tc.raw,
				got,
				got.String(),
				tc.want,
				tc.wantRendering,
			)
		}

		if got.AtLeast(3, 6) != tc.atLeast36 || got.AtLeast(3, 7) != tc.atLeast37 {
			t.Errorf(
				"ParseVersion(%q): AtLeast(3, 6) = %v, AtLeast(3, 7) = %v; want %v, %v",
				tc.raw,
				got.AtLeast(3, 6),
				got.AtLeast(3, 7),
				tc.atLeast36,
				tc.atLeast37,
			)
		}
	}
}

func TestIntegrationUsage(t *testing.T) {
	server, _, ctx := apiFixture(t)

	usage, err := server.Usage(ctx)
	if err != nil {
		t.Fatalf("server.Usage failed: %v", err)
	}

	if !strings.HasPrefix(usage, "usage: tmux") {
		t.Fatalf("expected usage to start with 'usage: tmux', got %q", usage)
	}
}

// openBSDTmux wraps the real tmux so the daemon reports an OpenBSD version string. With
// hideFeature, it also renames the tmux 3.6 evidence option to one tmux lacks, as an
// older daemon would.
func openBSDTmux(t *testing.T, binary string, dir string, hideFeature bool) string {
	t.Helper()

	rewrite := `s/#{\(q:\)\{0,1\}version}/openbsd-6.9/g`
	if hideFeature {
		rewrite += `; s/input-buffer-size/` + missingOption + `/g`
	}

	script := "#!/bin/sh\n" +
		"[ \"$1\" = -V ] && { echo 'tmux openbsd-6.9'; exit 0; }\n" +
		"for a do\n" +
		"\tshift\n" +
		"\tr=$(printf '%s' \"$a\" | sed -e '" + rewrite + "'; printf x)\n" +
		"\tset -- \"$@\" \"${r%x}\"\n" +
		"done\n" +
		"exec '" + binary + "' \"$@\"\n"

	wrapper := filepath.Join(dir, "tmux-openbsd")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return wrapper
}

const missingOption = "gotmux-missing-option"

// Pane creation decodes the new pane's identity record, which must carry the same
// feature evidence that admitted the unversioned daemon.
func assertOpenBSDPaneCreation(
	t *testing.T,
	ctx context.Context,
	binary string,
	session tmux.Session,
) {
	t.Helper()

	links, err := session.Windows(ctx)
	if err != nil || len(links) != 1 {
		t.Fatalf("Session.Windows = %v, %v, want one window", links, err)
	}

	window := links[0].Window()

	pane, err := window.ActivePane(ctx)
	if err != nil {
		t.Fatal(err)
	}

	split, err := pane.Split(ctx, tmux.SplitOptions{Direction: tmux.Vertical})
	if err != nil || !split.Valid() {
		t.Fatalf("Pane.Split = %v, %v, want a new pane", split, err)
	}

	out, err := exec.CommandContext(ctx, binary, "-V").Output()
	if err != nil {
		t.Fatal(err)
	}

	if !tmux.ParseVersion(strings.TrimSpace(string(out))).AtLeast(3, 8) {
		return
	}

	floating, err := window.NewPane(ctx, tmux.NewPaneOptions{Width: "20", Height: "5"})
	if err != nil || !floating.Valid() {
		t.Fatalf("Window.NewPane = %v, %v, want a new pane", floating, err)
	}

	child, err := floating.NewPane(ctx, tmux.NewPaneOptions{Width: "10", Height: "3"})
	if err != nil || !child.Valid() {
		t.Fatalf("Pane.NewPane = %v, %v, want a new pane", child, err)
	}
}

// tmux format lookup falls back to environment variables, so an older daemon with a
// global environment entry named like the evidence option must still be rejected.
func TestOpenBSDBuildRequiresFeatureEvidence(t *testing.T) {
	binary := os.Getenv("TMUX_TEST_BINARY")
	if binary == "" {
		binary = "tmux"
	}

	binary, err := exec.LookPath(binary)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) && os.Getenv("TMUX_INTEGRATION_REQUIRED") != "1" {
			t.Skip("tmux executable missing; set TMUX_INTEGRATION_REQUIRED=1 in integration CI")
		}

		t.Fatalf("tmux executable: %v", err)
	}

	ctx := integrationContext(t)

	for _, tc := range []struct {
		name        string
		hideFeature bool
	}{
		{name: "feature present", hideFeature: false},
		{name: "environment spoof", hideFeature: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			socket := filepath.Join(dir, "s")
			env := append(
				testEnvironment(dir),
				missingOption+"=1048576",
				"input-buffer-size=1048576",
			)

			t.Cleanup(func() {
				cmd := exec.CommandContext(ctx, binary, "-S", socket, "kill-server")
				cmd.Env = env
				_ = cmd.Run()
			})

			server, err := tmux.New(tmux.Config{
				Binary:     openBSDTmux(t, binary, dir, tc.hideFeature),
				SocketPath: socket,
				ConfigFile: "/dev/null",
				Env:        env,
				Dir:        dir,
			})
			if err != nil {
				t.Fatal(err)
			}

			session, err := server.NewSession(
				ctx,
				tmux.NewSessionOptions{Name: "startup", Program: tmux.Exec("/bin/sh")},
			)
			if tc.hideFeature != errors.Is(err, tmux.ErrUnsupported) ||
				(!tc.hideFeature && err != nil) {
				t.Fatalf("startup NewSession = %v, want unsupported=%v", err, tc.hideFeature)
			}

			if tc.hideFeature {
				cmd := exec.CommandContext(
					ctx,
					binary,
					"-S",
					socket,
					"-f",
					"/dev/null",
					"new-session",
					"-d",
					"-s",
					"live",
				)

				cmd.Env = env
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("start daemon: %v: %s", err, out)
				}
			}

			info, err := server.Probe(ctx)
			if tc.hideFeature {
				if !errors.Is(err, tmux.ErrUnsupported) {
					t.Fatalf("Probe of spoofed daemon = %+v, %v, want ErrUnsupported", info, err)
				}

				return
			}

			if err != nil || !supportedDaemonVersion(info.Version) || info.Version.AtLeast(3, 6) {
				t.Fatalf("Probe = %+v, %v, want an accepted unversioned build", info.Version, err)
			}

			assertOpenBSDPaneCreation(t, ctx, binary, session)
		})
	}
}
