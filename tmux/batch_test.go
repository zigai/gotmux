package tmux

import (
	"errors"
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
}
