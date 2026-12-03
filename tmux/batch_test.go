package tmux

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestBatchValidatesInputsAndGuards(t *testing.T) {
	s := localServer(t)
	id := fixtureIdentity(s)
	other := id
	other.PID++

	client := Client{h: handle{
		server: s,
		origin: id,
		id:     "/dev/pts/1",
		kind:   ObjectKindClient,
		client: clientCheck{name: "/dev/pts/1", pid: 42, created: 100},
	}}
	sess := Session{h: handle{server: s, origin: id, id: "$1", kind: ObjectKindSession}}
	win := Window{h: handle{server: s, origin: id, id: "@2", kind: ObjectKindWindow}}
	pane := Pane{h: handle{server: s, origin: id, id: "%3", kind: ObjectKindPane}}

	t.Run("merges and deduplicates guards", func(t *testing.T) {
		b := s.Batch().
			ClosePopup(client).
			SelectWindow(win, SelectWindowOptions{}).
			SelectPane(pane, SelectPaneOptions{}).
			SwitchClient(client, sess, SwitchOptions{}).
			SetServerUserOption("@a", "1").
			UnsetServerUserOption("@b").
			SetGlobalSessionUserOption("@c", `{"k":"v"}`).
			UnsetGlobalSessionUserOption("@d").
			SwitchClientKeyTable(client, KeyTable("prefix")).
			SendClientKey(client, Key("C-p"))

		if b.err != nil {
			t.Fatalf("unexpected batch error: %v", b.err)
		}

		if b.Len() != 10 {
			t.Fatalf("Len() = %d, want 10", b.Len())
		}

		if b.guard == nil || !b.guard.identity.sameDaemon(id) {
			t.Fatalf("guard identity = %+v, want %+v", b.guard, id)
		}

		if len(b.guard.clients) != 1 || b.guard.clients[0] != client.h.client {
			t.Fatalf("guard clients = %+v, want single deduplicated client", b.guard.clients)
		}
	})

	t.Run("rejects mismatched daemon identity", func(t *testing.T) {
		foreign := Session{h: handle{server: s, origin: other, id: "$2", kind: ObjectKindSession}}

		err := s.Batch().
			ClosePopup(client).
			SwitchClient(client, foreign, SwitchOptions{}).
			Run(t.Context())
		if !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("err = %v, want ErrInvalidHandle", err)
		}
	})

	t.Run("rejects invalid option names and values", func(t *testing.T) {
		cases := []struct {
			name string
			fn   func(*Batch) *Batch
		}{
			{
				"non-user option",
				func(b *Batch) *Batch { return b.SetServerUserOption("status", "on") },
			},
			{
				"array user option",
				func(b *Batch) *Batch { return b.SetServerUserOption("@foo[0]", "x") },
			},
			{
				"nul option value",
				func(b *Batch) *Batch { return b.SetGlobalSessionUserOption("@foo", "a\x00b") },
			},
			{
				"unset non-user",
				func(b *Batch) *Batch { return b.UnsetGlobalSessionUserOption("status") },
			},
			{"invalid key", func(b *Batch) *Batch { return b.SendClientKey(client, Key("")) }},
			{
				"invalid table",
				func(b *Batch) *Batch { return b.SwitchClientKeyTable(client, KeyTable("bad table")) },
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.fn(s.Batch()).Run(t.Context())
				if !errors.Is(err, ErrInvalidArgument) {
					t.Fatalf("err = %v, want ErrInvalidArgument", err)
				}
			})
		}
	})

	t.Run("empty batch succeeds without executing", func(t *testing.T) {
		if err := s.Batch().Run(t.Context()); err != nil {
			t.Fatalf("empty batch err = %v", err)
		}
	})

	t.Run("nil batch and invalid GuardServer rejected", func(t *testing.T) {
		var nilBatch *Batch
		if nilBatch.Len() != 0 {
			t.Fatalf("nilBatch.Len() = %d, want 0", nilBatch.Len())
		}

		if err := nilBatch.Run(t.Context()); !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("nilBatch.Run err = %v, want ErrInvalidHandle", err)
		}

		bad := ServerIdentity{
			Endpoint:       s.endpoint,
			ReportedSocket: "",
			PID:            0,
			Started:        time.Time{},
		}
		if err := s.Batch().GuardServer(bad).Run(t.Context()); !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("GuardServer(zero) err = %v, want ErrInvalidHandle", err)
		}
	})

	t.Run("scoped options, env, input, buffer, and incarnation guards", func(t *testing.T) {
		buf, err := NamedBuffer("batch-buf")
		if err != nil {
			t.Fatal(err)
		}

		paneInfo := PaneInfo{
			ID:        PaneID("%3"),
			WindowID:  WindowID("@2"),
			SessionID: PresentValue(SessionID("$1")),
			PID:       1234,
			TTY:       "/dev/pts/3",
			Dead:      false,
			h:         pane.h,
		}
		clientInfo := ClientInfo{
			Name:      ClientName("/dev/pts/1"),
			PID:       42,
			Created:   time.Unix(100, 0),
			Control:   false,
			SessionID: PresentValue(SessionID("$1")),
			h:         client.h,
		}

		b := s.Batch().
			GuardPane(paneInfo).
			GuardClientWritable(clientInfo).
			SetServerOption("escape-time", SetOptionOptions{Value: PresentValue("10")}).
			UnsetServerOption("escape-time", UnsetOptionOptions{}).
			SetGlobalSessionOption("status", SetOptionOptions{Value: PresentValue("off")}).
			UnsetGlobalSessionOption("status", UnsetOptionOptions{}).
			SetGlobalWindowOption("aggressive-resize", SetOptionOptions{Value: PresentValue("on")}).
			UnsetGlobalWindowOption("aggressive-resize", UnsetOptionOptions{}).
			SetGlobalWindowUserOption("@gw", "1").
			UnsetGlobalWindowUserOption("@gw").
			SetSessionOption(sess, "status", SetOptionOptions{Value: PresentValue("on")}).
			UnsetSessionOption(sess, "status", UnsetOptionOptions{}).
			SetSessionUserOption(sess, "@so", "v").
			UnsetSessionUserOption(sess, "@so").
			SetWindowOption(win, "monitor-activity", SetOptionOptions{Value: PresentValue("on")}).
			UnsetWindowOption(win, "monitor-activity", UnsetOptionOptions{}).
			SetWindowUserOption(win, "@wo", "v").
			UnsetWindowUserOption(win, "@wo").
			SetPaneOption(pane, "allow-rename", SetOptionOptions{Value: PresentValue("off")}).
			UnsetPaneOption(pane, "allow-rename", UnsetOptionOptions{}).
			SetPaneUserOption(pane, "@po", "v").
			UnsetPaneUserOption(pane, "@po").
			SetServerEnvironment("FOO", "bar").
			SetServerHiddenEnvironment("HFOO", "hbar").
			UnsetServerEnvironment("FOO").
			RemoveServerEnvironment("BAR").
			SetSessionEnvironment(sess, "SFOO", "sbar").
			SetSessionHiddenEnvironment(sess, "SHFOO", "shbar").
			UnsetSessionEnvironment(sess, "SFOO").
			RemoveSessionEnvironment(sess, "SBAR").
			SendKeys(pane, SendKeysOptions{}, KeyEnter).
			SendText(pane, "echo hi", SendKeysOptions{}).
			WriteBuffer(buf, []byte("hello")).
			PasteBuffer(pane, buf, PasteOptions{Delete: true}).
			DeleteBuffer(buf).
			ResizeWindow(win, Size{Width: 120, Height: 40}).
			ResizePane(pane, Size{Width: 60, Height: 20}).
			SelectLayout(win, LayoutEvenHorizontal).
			SetPaneTitle(pane, "worker").
			RenameWindow(win, "main").
			RenameSession(sess, "work").
			RespawnPane(pane, RespawnOptions{KillRunning: true, Program: Exec("/bin/sh")}).
			KillPane(pane).
			KillWindow(win).
			KillSession(sess)

		if b.err != nil {
			t.Fatalf("unexpected batch error: %v", b.err)
		}

		if !bytes.Equal(b.input, []byte("hello")) {
			t.Fatalf("b.input = %q, want hello", b.input)
		}

		wantCommands := []struct {
			name string
			args []string
		}{
			{"set-option", []string{"-s", "--", "escape-time", "10"}},
			{"set-option", []string{"-s", "-u", "--", "escape-time"}},
			{"set-option", []string{"-g", "--", "status", "off"}},
			{"set-option", []string{"-g", "-u", "--", "status"}},
			{"set-option", []string{"-g", "-w", "--", "aggressive-resize", "on"}},
			{"set-option", []string{"-g", "-w", "-u", "--", "aggressive-resize"}},
			{"set-option", []string{"-g", "-w", "--", "@gw", "1"}},
			{"set-option", []string{"-g", "-w", "-u", "--", "@gw"}},
			{"set-option", []string{"-t", "$1", "--", "status", "on"}},
			{"set-option", []string{"-t", "$1", "-u", "--", "status"}},
			{"set-option", []string{"-t", "$1", "--", "@so", "v"}},
			{"set-option", []string{"-t", "$1", "-u", "--", "@so"}},
			{"set-option", []string{"-w", "-t", "@2", "--", "monitor-activity", "on"}},
			{"set-option", []string{"-w", "-t", "@2", "-u", "--", "monitor-activity"}},
			{"set-option", []string{"-w", "-t", "@2", "--", "@wo", "v"}},
			{"set-option", []string{"-w", "-t", "@2", "-u", "--", "@wo"}},
			{"set-option", []string{"-p", "-t", "%3", "--", "allow-rename", "off"}},
			{"set-option", []string{"-p", "-t", "%3", "-u", "--", "allow-rename"}},
			{"set-option", []string{"-p", "-t", "%3", "--", "@po", "v"}},
			{"set-option", []string{"-p", "-t", "%3", "-u", "--", "@po"}},
			{"set-environment", []string{"-g", "--", "FOO", "bar"}},
			{"set-environment", []string{"-g", "-h", "--", "HFOO", "hbar"}},
			{"set-environment", []string{"-g", "-u", "--", "FOO"}},
			{"set-environment", []string{"-g", "-r", "--", "BAR"}},
			{"set-environment", []string{"-t", "$1", "--", "SFOO", "sbar"}},
			{"set-environment", []string{"-t", "$1", "-h", "--", "SHFOO", "shbar"}},
			{"set-environment", []string{"-t", "$1", "-u", "--", "SFOO"}},
			{"set-environment", []string{"-t", "$1", "-r", "--", "SBAR"}},
			{"send-keys", []string{"-t", "%3", "--", "Enter"}},
			{"send-keys", []string{"-t", "%3", "-l", "--", "echo hi"}},
			{"load-buffer", []string{"-b", "batch-buf", "--", "-"}},
			{"paste-buffer", []string{"-b", "batch-buf", "-t", "%3", "-d"}},
			{"delete-buffer", []string{"-b", "batch-buf"}},
			{"resize-window", []string{"-t", "@2", "-x", "120", "-y", "40"}},
			{"resize-pane", []string{"-t", "%3", "-x", "60", "-y", "20"}},
			{"select-layout", []string{"-t", "@2", "--", "even-horizontal"}},
			{"select-pane", []string{"-t", "%3", "-T", "worker"}},
			{"rename-window", []string{"-t", "@2", "--", "main"}},
			{"rename-session", []string{"-t", "$1", "--", "work"}},
			{
				"respawn-pane",
				[]string{
					"-t",
					"%3",
					"-k",
					"--",
					"/bin/sh",
					"-c",
					`exec "$@"`,
					"gotmux-exec",
					"/bin/sh",
				},
			},
			{"kill-pane", []string{"-t", "%3"}},
			{"kill-window", []string{"-t", "@2"}},
			{"kill-session", []string{"-t", "$1"}},
		}

		if len(b.nodes) != len(wantCommands) {
			t.Fatalf("node count = %d, want %d", len(b.nodes), len(wantCommands))
		}

		for i, want := range wantCommands {
			got := b.nodes[i]

			gotArgs := make([]string, len(got.args))
			for j, a := range got.args {
				gotArgs[j] = a.text
			}

			if got.name != want.name || !slices.Equal(gotArgs, want.args) {
				t.Fatalf(
					"node[%d] = %s %v, want %s %v",
					i,
					got.name,
					gotArgs,
					want.name,
					want.args,
				)
			}
		}

		if len(b.guard.panes) != 1 || b.guard.panes[0].pid != 1234 {
			t.Fatalf("guard panes = %+v, want 1 pane check", b.guard.panes)
		}

		if len(b.guard.clients) != 1 || !b.guard.clients[0].requireWritable {
			t.Fatalf("guard clients = %+v, want writable client check", b.guard.clients)
		}

		if err := s.Batch().
			WriteBuffer(buf, nil).
			Run(t.Context()); !errors.Is(
			err,
			ErrUnsupported,
		) {
			t.Fatalf("empty WriteBuffer err = %v, want ErrUnsupported", err)
		}

		if err := s.Batch().
			WriteBuffer(buf, []byte("a")).
			WriteBuffer(buf, []byte("b")).
			Run(t.Context()); !errors.Is(
			err,
			ErrInvalidArgument,
		) {
			t.Fatalf("duplicate WriteBuffer err = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("preserves conflicting writable client session guards", func(t *testing.T) {
		ciA := ClientInfo{
			Name:      ClientName("/dev/pts/1"),
			PID:       42,
			Created:   time.Unix(100, 0),
			SessionID: PresentValue(SessionID("$1")),
			h:         client.h,
		}
		ciB := ciA
		ciB.SessionID = PresentValue(SessionID("$2"))

		b := s.Batch().GuardClientWritable(ciA).GuardClientWritable(ciB)
		if b.err != nil {
			t.Fatalf("unexpected error: %v", b.err)
		}

		if len(b.guard.clients) != 2 {
			t.Fatalf(
				"guard clients = %+v, want both conflicting session guards preserved",
				b.guard.clients,
			)
		}
	})

	t.Run("rejects oversized or control WriteBuffer before copying", func(t *testing.T) {
		buf, err := NamedBuffer("oversized")
		if err != nil {
			t.Fatal(err)
		}

		smallSrv := *s
		smallSrv.config.Limits.InputBytes = 4

		bOver := smallSrv.Batch().WriteBuffer(buf, []byte("12345"))
		if !errors.Is(bOver.err, ErrInputLimit) {
			t.Fatalf("oversized WriteBuffer err = %v, want ErrInputLimit", bOver.err)
		}

		if bOver.input != nil {
			t.Fatalf("oversized WriteBuffer copied payload before rejecting")
		}

		ctrlSrv := *s
		ctrlSrv.conn = &Connection{}

		bCtrl := ctrlSrv.Batch().WriteBuffer(buf, []byte("ok"))
		if !errors.Is(bCtrl.err, ErrTransportUnsupported) {
			t.Fatalf("control WriteBuffer err = %v, want ErrTransportUnsupported", bCtrl.err)
		}

		if bCtrl.input != nil {
			t.Fatalf("control WriteBuffer copied payload before rejecting")
		}
	})
}
