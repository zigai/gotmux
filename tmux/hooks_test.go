package tmux

import (
	"context"
	"strings"
	"testing"
)

func TestHookAndBindingPayloadsNeverEvaluate(t *testing.T) {
	p := parsePayload(`send-keys "literal;#{pane_id}" ; display-message "done"`)

	commands, ok := p.Commands()
	if !ok || len(commands) != 2 || commands[0].Args()[0] != "literal;#{pane_id}" {
		t.Fatal(commands, ok)
	}

	p = parsePayload(`if-shell 1 { display-message nested }`)
	if _, ok = p.Commands(); ok || p.Raw() == "" {
		t.Fatal("unknown syntax not preserved")
	}

	b := parseBinding(
		`bind-key -r -T prefix C-a send-keys "literal;" ; display-message done`,
		KeyTablePrefix,
	)
	if !b.Parsed || !b.Repeat || b.Key != "C-a" {
		t.Fatal(b)
	}

	commands, ok = b.Payload.Commands()
	if !ok || len(commands) != 2 {
		t.Fatal(commands, ok)
	}
}

func TestParseBindingPreservesUnparsedPayloads(t *testing.T) {
	t.Parallel()

	t.Run("brace and evaluated payloads keep header metadata", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			raw         string
			defaultTbl  KeyTable
			wantTable   KeyTable
			wantKey     Key
			wantRepeat  bool
			wantPayload string
		}{
			{
				name:        "command-prompt with escaped dollar key",
				raw:         `bind-key    -T prefix \$      command-prompt -I "#S" { rename-session "%%" }`,
				wantTable:   KeyTablePrefix,
				wantKey:     "$",
				wantPayload: `command-prompt -I "#S" { rename-session "%%" }`,
			},
			{
				name:        "command-prompt with escaped single quote key",
				raw:         `bind-key    -T prefix \'      command-prompt -p index { select-window -t ":%%" }`,
				wantTable:   KeyTablePrefix,
				wantKey:     "'",
				wantPayload: `command-prompt -p index { select-window -t ":%%" }`,
			},
			{
				name:        "command-prompt with comma key",
				raw:         `bind-key    -T prefix ,       command-prompt -I "#W" { rename-window "%%" }`,
				wantTable:   KeyTablePrefix,
				wantKey:     ",",
				wantPayload: `command-prompt -I "#W" { rename-window "%%" }`,
			},
			{
				name: "display-menu with nested brace blocks",
				raw: `bind-key    -T prefix <       display-menu -T "win" ` +
					`Swap s { swap-window } Rename n { command-prompt { rename-window "%%" } }`,
				wantTable: KeyTablePrefix,
				wantKey:   "<",
				wantPayload: `display-menu -T "win" ` +
					`Swap s { swap-window } Rename n { command-prompt { rename-window "%%" } }`,
			},
			{
				name: "repeatable if-shell with brace blocks",
				raw: `bind-key -r -T prefix M-Up    if-shell -F "#{?floating_pane_flag}" ` +
					`{ resize-pane -D -5 } { resize-pane -U 5 }`,
				wantTable:  KeyTablePrefix,
				wantKey:    "M-Up",
				wantRepeat: true,
				wantPayload: `if-shell -F "#{?floating_pane_flag}" ` +
					`{ resize-pane -D -5 } { resize-pane -U 5 }`,
			},
			{
				name:        "root shorthand -n with brace block",
				raw:         `bind-key -n F5 if-shell 1 { display-message ok }`,
				wantTable:   "root",
				wantKey:     "F5",
				wantPayload: `if-shell 1 { display-message ok }`,
			},
			{
				name:        "unquoted variable expansion in payload",
				raw:         `bind-key -T prefix x run-shell $HOME/script.sh`,
				wantTable:   KeyTablePrefix,
				wantKey:     "x",
				wantPayload: `run-shell $HOME/script.sh`,
			},
			{
				name:        "tilde expansion in payload",
				raw:         `bind-key -T prefix y run-shell ~/script.sh`,
				wantTable:   KeyTablePrefix,
				wantKey:     "y",
				wantPayload: `run-shell ~/script.sh`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				got := parseBinding(tc.raw, tc.defaultTbl)
				if got.Table != tc.wantTable || got.Key != tc.wantKey ||
					got.Repeat != tc.wantRepeat {
					t.Fatalf("header = (%q, %q, repeat=%v), want (%q, %q, repeat=%v)",
						got.Table, got.Key, got.Repeat, tc.wantTable, tc.wantKey, tc.wantRepeat)
				}

				if got.Parsed {
					t.Fatalf("expected Parsed=false for %q", tc.raw)
				}

				if got.Raw() != tc.raw {
					t.Fatalf("Raw() = %q, want %q", got.Raw(), tc.raw)
				}

				if got.Payload.Raw() != tc.wantPayload {
					t.Fatalf("Payload.Raw() = %q, want %q", got.Payload.Raw(), tc.wantPayload)
				}

				if cmds, ok := got.Payload.Commands(); ok || len(cmds) != 0 {
					t.Fatalf("Payload.Commands() = (%+v, %v), want (nil, false)", cmds, ok)
				}

				listed := parseBindingsLines([]byte(tc.raw+"\n"), tc.defaultTbl, tc.wantTable)
				if len(listed) != 1 || listed[0].Key != tc.wantKey {
					t.Fatalf("parseBindingsLines dropped binding: got %+v", listed)
				}
			})
		}
	})

	t.Run("escaped and quoted keys parse commands cleanly", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			raw       string
			wantTable KeyTable
			wantKey   Key
			wantCmd   string
		}{
			{`bind-key    -T prefix \;      last-pane`, KeyTablePrefix, ";", "last-pane"},
			{`bind-key    -T prefix \{      swap-pane -U`, KeyTablePrefix, "{", "swap-pane"},
			{`bind-key    -T prefix \}      swap-pane -D`, KeyTablePrefix, "}", "swap-pane"},
			{`bind-key    -T prefix \~      show-messages`, KeyTablePrefix, "~", "show-messages"},
			{`bind-key    -T prefix \"      split-window`, KeyTablePrefix, `"`, "split-window"},
			{`bind-key    -T prefix \#      list-buffers`, KeyTablePrefix, "#", "list-buffers"},
			{`bind-key    -T prefix -       delete-buffer`, KeyTablePrefix, "-", "delete-buffer"},
			{
				`bind-key    -T copy-mode "M-{" send-keys -X previous-paragraph`,
				KeyTableCopyMode,
				"M-{",
				"send-keys",
			},
			{`bind-key -- x display-message hi`, KeyTablePrefix, "x", "display-message"},
		}

		for _, tc := range cases {
			got := parseBinding(tc.raw, "")
			if !got.Parsed || got.Table != tc.wantTable || got.Key != tc.wantKey {
				t.Fatalf(
					"parseBinding(%q) = %+v, want parsed (%q, %q)",
					tc.raw,
					got,
					tc.wantTable,
					tc.wantKey,
				)
			}

			cmds, ok := got.Payload.Commands()
			if !ok || len(cmds) != 1 || cmds[0].Name() != tc.wantCmd {
				t.Fatalf(
					"parseBinding(%q) commands = %+v (%v), want [%s]",
					tc.raw,
					cmds,
					ok,
					tc.wantCmd,
				)
			}
		}
	})

	t.Run("malformed headers are rejected", func(t *testing.T) {
		t.Parallel()

		for _, raw := range []string{
			"",
			"bind-key",
			"bind-key -T",
			"bind-key -T prefix",
			"bind-key -T prefix x",
			"bind-key -T prefix x   ",
			"bind-key -N",
			"bind-key -T prefix --",
			"bind-key -T prefix InvalidKey display-message hi",
			`bind-key -T "bad table" x display-message hi`,
			"unbind-key -T prefix x",
		} {
			got := parseBinding(raw, KeyTablePrefix)
			if got.Key != "" || got.Parsed {
				t.Fatalf("parseBinding(%q) = %+v, want empty unparsed BindingInfo", raw, got)
			}
		}
	})
}

func TestKeyValidCaseAndAliases(t *testing.T) {
	keys := map[string]bool{
		"Enter":                        true,
		"enter":                        true,
		"ENTER":                        true,
		"Escape":                       true,
		"escape":                       true,
		"Space":                        true,
		"space":                        true,
		"Tab":                          true,
		"tab":                          true,
		"PgUp":                         true,
		"pgup":                         true,
		"PgDn":                         true,
		"pgdn":                         true,
		"KP0":                          true,
		"kp0":                          true,
		"KPEnter":                      true,
		"C-a":                          true,
		"c-a":                          true,
		"M-x":                          true,
		"m-x":                          true,
		"F1":                           true,
		"f1":                           true,
		"F12":                          true,
		"f12":                          true,
		"F63":                          false,
		"F13":                          false,
		"F01":                          false,
		"KPMul":                        false,
		"KPPlus":                       false,
		"KPMinus":                      false,
		"KPDiv":                        false,
		"KPDel":                        false,
		"KP*":                          true,
		"KP+":                          true,
		"KP-":                          true,
		"KP/":                          true,
		"KP.":                          true,
		"C-Any":                        false,
		"M-None":                       false,
		"User1000":                     true,
		"User1001":                     false,
		"MouseDown1Control10":          false,
		"MouseMovePane":                true,
		"MouseDown11Pane":              true,
		"Any":                          true,
		"any":                          true,
		"None":                         true,
		"none":                         true,
		"User0":                        true,
		"user0":                        false,
		"User9":                        true,
		"User63":                       true,
		"MouseDown1Pane":               true,
		"mousedown1pane":               true,
		"MouseUp1Pane":                 true,
		"MouseDrag1Pane":               true,
		"MouseDragEnd1Pane":            true,
		"WheelUpPane":                  true,
		"WheelDownPane":                true,
		"DoubleClick1Pane":             true,
		"TripleClick1Pane":             true,
		"SecondClick1Pane":             true,
		"MouseDown1Status":             true,
		"MouseDown1StatusLeft":         true,
		"MouseDown1StatusRight":        true,
		"MouseDown1SideStatus":         true,
		"MouseDown1SideStatusLeft":     true,
		"MouseDown1SideStatusRight":    true,
		"MouseDown1SideStatusDefault":  true,
		"MouseDrag1SideStatusBorder":   true,
		"DoubleClick1SideStatusBorder": true,
		"WheelUpSideStatus":            true,
		"WheelDownSideStatus":          true,
		"MouseDown1Border":             true,
		"MouseDown1Empty":              true,
		"MouseDown1ScrollbarUp":        true,
		"MouseDown1Control7":           true,
		"M-MouseDown1Pane":             true,
		"C-MouseDown1Status":           true,
		"S-WheelUpPane":                true,
		"C-M-x":                        true,
		"^a":                           true,
		"":                             false,
		"C-":                           false,
		"M-":                           false,
		"User":                         false,
		"User-1":                       false,
		"MouseDown1":                   false,
		"WheelUp":                      false,
		"InvalidKey":                   false,
		"a\x00b":                       false,
		"\x00":                         false,
		"\x01":                         false,
		"\x7f":                         false,
	}
	for k, want := range keys {
		got := Key(k).Valid()
		if got != want {
			t.Errorf("Key(%q).Valid() = %v, want %v", k, got, want)
		}
	}
}

func TestBindingNoMatchKeepsTransportFailures(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrOutputLimit, ErrProtocol, ErrClosed} {
		err := &CommandError{
			Command: "list-keys",
			Result:  Result{Stdout: nil, Stderr: []byte("unknown key: x\n"), ExitCode: 1},
			Outcome: Outcome{Effect: EffectUnspecified, Steps: nil, Created: nil},
			Timeout: TimeoutSourceNone,
			Err:     cause,
		}
		if bindingQueryNoMatch(err, BindingsOptions{
			Table:      "",
			Key:        "x",
			FirstMatch: false,
			NotesOnly:  false,
			Prefix:     "",
		}) {
			t.Errorf("transport failure %v was classified as no match", cause)
		}
	}
}

func FuzzParseBinding(f *testing.F) {
	seeds := []string{
		`bind-key -r -T prefix C-a send-keys "literal;" ; display-message done`,
		`bind-key -r -T prefix C-o rotate-window`,
		`bind-key -T root F12 set-option -t $0 @e1 1 \; set-option -t $0 @e2 2`,
		`bind-key -T copy-mode-vi 'y' send-keys -X copy-selection-and-cancel`,
		`bind-key -N "custom note" -T prefix x run-shell "echo 'hello; world'"`,
		`bind-key -- key cmd`,
		`bind-key -T root Enter send-keys Enter`,
		`bind-key`,
		`bind-key -T`,
		`bind-key -N`,
		``,
		`bind-key -T prefix "M-x" split-window -h`,
		`bind-key -T prefix \$ command-prompt -I "#S" { rename-session "%%" }`,
		`bind-key -T prefix \; last-pane`,
		`bind-key -r -T prefix M-Up if-shell -F "#{?floating_pane_flag}" { resize-pane -D -5 } { resize-pane -U 5 }`,
	}

	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 2048 || strings.IndexByte(raw, 0) >= 0 {
			return
		}

		b := parseBinding(raw, KeyTablePrefix)
		if b.Key != "" {
			if !b.Key.Valid() || !b.Table.Valid() {
				t.Fatalf(
					"parseBinding populated invalid key (%q) or table (%q): %+v",
					b.Key,
					b.Table,
					b,
				)
			}

			if b.Raw() != raw {
				t.Fatalf("parseBinding corrupted Raw: got %q, want %q", b.Raw(), raw)
			}
		}

		if b.Parsed {
			assertValidParsedBinding(t, b)
		}
	})
}

func FuzzParseBindingNote(f *testing.F) {
	seeds := []string{
		"C-b Tab     Switch to a window",
		"C-b Space   Select next layout",
		"C-b !       Break pane to a new window",
		"C-b F12 Note with multiple words",
		"F12 Note",
		"MYPREFIX Tab Some Note",
		"",
		"NoSpaces",
		"Single Space",
		"   Leading and trailing   ",
		"Multiple    Spaces    Everywhere",
	}

	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 2048 {
			return
		}

		note := parseBindingNote(raw, BindingsOptions{
			Table:      "",
			Key:        "",
			FirstMatch: false,
			NotesOnly:  true,
			Prefix:     "",
		})

		if note.Raw != raw {
			t.Fatalf("parseBindingNote corrupted Raw: got %q, want %q", note.Raw, raw)
		}
	})
}

func assertValidParsedBinding(t *testing.T, b BindingInfo) {
	t.Helper()

	if !b.Key.Valid() || !b.Table.Valid() {
		t.Fatalf(
			"parseBinding marked invalid key (%q) or table (%q) as parsed: %+v",
			b.Key,
			b.Table,
			b,
		)
	}

	cmds, ok := b.Payload.Commands()
	if !ok || len(cmds) == 0 {
		t.Fatalf("parseBinding marked parsed but has empty/missing commands: %+v", b)
	}

	for i, c := range cmds {
		if !c.Valid() {
			t.Fatalf("parseBinding command %d is invalid: %+v", i, c)
		}
	}
}
