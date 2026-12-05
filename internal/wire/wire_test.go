package wire

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRecordRoundTrip(t *testing.T) {
	values := []string{
		"",
		"a\tb\r\nc",
		"\\\"'$;#{pane_id}",
		"\x00\xff\xfe",
		"%end 1 9 1\n%begin 1 10 1\n",
		strings.Repeat("x", 10000),
	}
	wire := EncodeRecord(values)

	gotWire, got, err := ReadRecord(bytes.NewReader(wire), int64(len(wire)))
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, values) || !bytes.Equal(gotWire, wire) {
		t.Fatalf("round-trip mismatch: %#v", got)
	}

	gotWireOnly, err := ReadRecordWire(bytes.NewReader(wire), int64(len(wire)))
	if err != nil || !bytes.Equal(gotWireOnly, wire) {
		t.Fatalf("ReadRecordWire mismatch: %v", err)
	}

	gotFieldsOnly, err := ReadRecordFields(bytes.NewReader(wire), int64(len(wire)))
	if err != nil || !reflect.DeepEqual(gotFieldsOnly, values) {
		t.Fatalf("ReadRecordFields mismatch: %v", err)
	}

	rows, err := ParseRecords(append(wire, wire...), len(values))
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}

	if _, _, err = ReadRecord(bytes.NewReader(wire), int64(len(wire)-1)); err == nil {
		t.Fatal("accepted over-limit record")
	}
}

func TestQuotedRecordFields(t *testing.T) {
	// tmux 3.8 quotes newlines; 3.6 and 3.7 leave them raw.
	data := []byte("TGO1:7:=|=a\\|b|=c\\\\|=d\\\ne\nf|3:x,y,=\\ \\#\\{|=%end 1 2 1\nTGO1:0:|\nrest")
	want := []string{"", "a|b", `c\`, "d\ne\nf", "x,y", " #{", "%end 1 2 1\nTGO1:0:"}
	record := data[:len(data)-len("rest")]

	reader := bytes.NewReader(data)

	got, err := ReadRecordFields(reader, int64(len(data)))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %#v, %v", got, err)
	}

	if reader.Len() != len("rest") {
		t.Fatalf("left %d bytes unread", reader.Len())
	}

	gotWire, err := ReadRecordWire(bytes.NewReader(data), int64(len(data)))
	if err != nil || !bytes.Equal(gotWire, record) {
		t.Fatalf("wire = %q, %v", gotWire, err)
	}

	if _, err = ReadRecordFields(bytes.NewReader(record), int64(len(record)-1)); err == nil {
		t.Fatal("accepted over-limit record")
	}
}

func TestMalformedRecords(t *testing.T) {
	for _, data := range []string{
		"",
		"TGO2:0:\n",
		"TGO1:01:0:,\n",
		"TGO1:1:00:,\n",
		"TGO1:1:9999999999999999999999999:",
		"TGO1:1025:\n",
		"TGO1:1:3:ab,\n",
		"TGO1:1:0:;\n",
		"TGO1:0:\r\n",
		"TGO1:-1:\n",
		"TGO1:1:1:a,",
		"TGO1:1:=a",
		"TGO1:1:=a\\",
		"TGO1:1:=a\\|\n",
		"TGO1:1:=a|",
		"TGO1:1:=a|x\n",
		"TGO1:2:=a|\n",
		"TGO1:1:a|\n",
	} {
		t.Run(data, func(t *testing.T) {
			if _, _, err := ReadRecord(
				bytes.NewReader([]byte(data)),
				int64(len(data)),
			); err == nil {
				t.Fatal("accepted malformed record")
			}
		})
	}

	rows, err := ParseRecords(nil, 2)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("empty result: %#v %v", rows, err)
	}

	if _, err = ParseRecords(EncodeRecord([]string{"x"}), 2); !errors.Is(err, ErrRecord) {
		t.Fatal(err)
	}
}

func TestQuotedWords(t *testing.T) {
	for _, text := range []string{
		"",
		"a b",
		"a\tb\n",
		`;'"\$#{}[]`,
		"\\;",
		"--",
		"\xff\xfe",
		"${HOME}",
		"$(touch never)",
		"`date`",
		"~",
		"~/file",
		"~root",
	} {
		var b strings.Builder
		if err := WriteQuoted(&b, text); err != nil {
			t.Fatal(err)
		}

		words, err := ParseWords(b.String())
		if err != nil || len(words) != 1 || words[0] != text {
			t.Fatalf("%q -> %q -> %#v (%v)", text, b.String(), words, err)
		}
	}

	var b strings.Builder
	if err := WriteQuoted(&b, "x\x00y"); err == nil {
		t.Fatal("NUL accepted")
	}
}

func TestParseWordsEscapesAndComments(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{`\e`, []string{"\x1b"}},
		{`\s`, []string{" "}},
		{`\q`, []string{"q"}},
		{`x # comment`, []string{"x"}},
		{`x#literal`, []string{"x#literal"}},
		{`"#literal"`, []string{"#literal"}},
	} {
		got, err := ParseWords(tc.input)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseWords(%q) = %#v, %v; want %#v", tc.input, got, err, tc.want)
		}
	}
}

func TestNextWordStopsBeforeUnparsedTail(t *testing.T) {
	word, rest, ok, err := NextWord(`  \;   command-prompt { rename-window "%%" }`)
	if err != nil || !ok || word != ";" || rest != `   command-prompt { rename-window "%%" }` {
		t.Fatalf("NextWord = (%q, %q, %v, %v)", word, rest, ok, err)
	}

	word, rest, ok, err = NextWord("  # comment only")
	if err != nil || ok || word != "" || rest != "" {
		t.Fatalf("NextWord(comment) = (%q, %q, %v, %v)", word, rest, ok, err)
	}

	word, rest, ok, err = NextWord("\\\n  next")
	if err != nil || !ok || word != "next" || rest != "" {
		t.Fatalf("NextWord(line continuation) = (%q, %q, %v, %v)", word, rest, ok, err)
	}
}

// A "$" not followed by a name, such as the session ID "$0" in hooks, stays literal.
func TestParseWordsRefusesSyntaxTmuxEvaluates(t *testing.T) {
	for _, input := range []string{
		`$HOME`,
		`a$HOME`,
		`${HOME}`,
		`"$HOME"`,
		`"a $_x"`,
		`~`,
		`~/x`,
		`"~/x"`,
		`a"~"`,
		`a#{pane_id}`,
		`{ a }`,
		`a;b`,
	} {
		if got, err := ParseWords(input); !errors.Is(err, ErrCommandText) {
			t.Errorf("ParseWords(%q) = %#v, %v; want ErrCommandText", input, got, err)
		}
	}

	for _, tc := range []struct {
		input string
		want  []string
	}{
		{`'$HOME'`, []string{"$HOME"}},
		{`\$HOME`, []string{"$HOME"}},
		{`'~/x'`, []string{"~/x"}},
		{`a~`, []string{"a~"}},
		{`"a~"`, []string{"a~"}},
		{`"$0" $1 $() a$ $`, []string{"$0", "$1", "$()", "a$", "$"}},
	} {
		got, err := ParseWords(tc.input)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseWords(%q) = %#v, %v; want %#v", tc.input, got, err, tc.want)
		}
	}
}

func TestEscapeArgTrailingSemicolon(t *testing.T) {
	// Reference cmd_parse_from_arguments behavior from the pinned tmux parser.
	for _, input := range []string{";", "x;", `x\;`, `x\\;`, `a;b`, `\`, "", ";;"} {
		encoded := EscapeArg(input)

		decoded := encoded
		if strings.HasSuffix(encoded, ";") {
			if len(encoded) < 2 || encoded[len(encoded)-2] != '\\' {
				t.Fatal("argument became command separator")
			}

			decoded = encoded[:len(encoded)-2] + ";"
		}

		if decoded != input {
			t.Fatalf("%q -> %q -> %q", input, encoded, decoded)
		}
	}
}

func TestDecodeOctal(t *testing.T) {
	got, err := DecodeOctal([]byte(`a\000\012\015\134\377`), 6)
	if err != nil || !bytes.Equal(got, []byte{'a', 0, '\n', '\r', '\\', 255}) {
		t.Fatalf("%q %v", got, err)
	}

	for _, s := range []string{`\`, `\12`, `\12x`, `\400`, `\999`} {
		if _, err := DecodeOctal([]byte(s), 100); err == nil {
			t.Errorf("accepted %q", s)
		}
	}

	if _, err := DecodeOctal([]byte("abc"), 2); err == nil {
		t.Fatal("overflow accepted")
	}

	if _, err := DecodeOctal(nil, -1); err == nil {
		t.Fatal("negative limit")
	}
}

func TestSequenceParsing(t *testing.T) {
	parts, err := SplitSequence(`send-keys "a;b" ; display-message 'c;d'`)
	if err != nil || len(parts) != 2 {
		t.Fatalf("%#v %v", parts, err)
	}

	parts, err = SplitBindingSequence(`bind-key x display-message one \; display-message two`)
	if err != nil || len(parts) != 2 {
		t.Fatalf("SplitBindingSequence = %#v, %v; want two commands", parts, err)
	}

	for _, tc := range []struct {
		input string
		want  []string
	}{
		{`display -p a\;b`, []string{`display -p a\;b`}},
		{`display -p x # comment ; ignored`, []string{`display -p x`}},
	} {
		got, err := SplitSequence(tc.input)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitSequence(%q) = %#v, %v; want %#v", tc.input, got, err, tc.want)
		}
	}

	for _, s := range []string{`{display}`, `x ; ; y`, `x "unterminated`, "x\ny"} {
		if _, err := SplitSequence(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func FuzzRecords(f *testing.F) {
	for _, s := range []string{
		"",
		"x\ny",
		"\x00\xff",
		"%end 8 10 1\nTGO1:1:0:,\n",
		"TGO1:2:=a\\|b|1:c,\n",
	} {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 8192 {
			return
		}

		wire := EncodeRecord([]string{string(data), ""})

		got, err := ParseRecords(wire, 2)
		if err != nil || got[0][0] != string(data) || got[0][1] != "" {
			t.Fatalf("roundtrip: %v", err)
		}

		_, _, _ = ReadRecord(bytes.NewReader(data), int64(len(data)))
	})
}

func FuzzWriteQuoted(f *testing.F) {
	f.Add(`a;$HOME "x"`)
	f.Add("\xff\n")
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 4096 || strings.IndexByte(s, 0) >= 0 {
			return
		}

		var b strings.Builder
		if err := WriteQuoted(&b, s); err != nil {
			t.Fatal(err)
		}

		w, err := ParseWords(b.String())
		if err != nil || len(w) != 1 || w[0] != s {
			t.Fatalf("quote round-trip: %v", err)
		}
	})
}

func FuzzDecodeOctal(f *testing.F) {
	f.Add([]byte(`\000\377`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 8192 {
			return
		}

		out, _ := DecodeOctal(b, 2048)
		if len(out) > 2048 {
			t.Fatal("limit")
		}
	})
}

func TestExpressionsFormat(t *testing.T) {
	t.Parallel()

	if got := ExpressionsFormat(nil); got != "TGO1:0:" {
		t.Fatalf("ExpressionsFormat(nil) = %q, want %q", got, "TGO1:0:")
	}

	if got := ExpressionsFormat([]string{"#{pane_id}"}); got != ExpressionFormat("#{pane_id}") {
		t.Fatalf("ExpressionsFormat(single) = %q, want %q", got, ExpressionFormat("#{pane_id}"))
	}

	multi := ExpressionsFormat([]string{"#{session_name}", "#{window_name}"})
	want := "TGO1:2:#{n:#{l:}#{session_name}}:#{session_name},#{n:#{l:}#{window_name}}:#{window_name},"

	if multi != want {
		t.Fatalf("ExpressionsFormat(multi) = %q, want %q", multi, want)
	}
}
