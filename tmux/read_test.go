package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/gotmux/internal/wire"
)

func readFixtureRequests(t *testing.T, kinds ...ObjectKind) []readRequest {
	t.Helper()

	requests := make([]readRequest, 0, len(kinds))
	for _, kind := range kinds {
		req, err := listRequest(kind, QueryOptions{Filter: "", ExtraFields: nil}, "")
		if err != nil {
			t.Fatal(err)
		}

		requests = append(requests, req)
	}

	return requests
}

func readFixtureRow(req readRequest) string {
	return string(wire.EncodeRecord(make([]string, len(req.fields))))
}

func readFixtureOutput(s *Server, parts ...string) []byte {
	return []byte(fixtureIdentityRecord(s) + strings.Join(parts, ""))
}

var readFixtureBoundary = string(wire.EncodeRecord(nil))

func TestDecodeReadAssignsRowsAcrossEmptyMiddleList(t *testing.T) {
	s := localServer(t)
	requests := readFixtureRequests(t, ObjectKindSession, ObjectKindClient, ObjectKindPane)

	data := readFixtureOutput(
		s,
		readFixtureRow(requests[0]),
		readFixtureBoundary,
		readFixtureBoundary,
		readFixtureRow(requests[2]),
		readFixtureRow(requests[2]),
	)

	info, rows, err := s.decodeRead(data, true, requests)
	if err != nil {
		t.Fatal(err)
	}

	if got := []int{
		len(rows[0]),
		len(rows[1]),
		len(rows[2]),
	}; got[0] != 1 || got[1] != 0 ||
		got[2] != 2 {
		t.Fatalf("rows per request = %v, want [1 0 2]", got)
	}

	if !info.Identity.sameDaemon(fixtureIdentity(s)) {
		t.Fatalf("identity = %+v, want fixture daemon", info.Identity)
	}
}

func TestDecodeReadRejectsMalformedOutput(t *testing.T) {
	s := localServer(t)
	requests := readFixtureRequests(t, ObjectKindSession, ObjectKindPane)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated before boundary", readFixtureOutput(s, readFixtureRow(requests[0]))},
		{"extra boundary", readFixtureOutput(
			s, readFixtureRow(requests[0]), readFixtureBoundary, readFixtureRow(requests[1]), readFixtureBoundary,
		)},
		{"row shaped for another request", readFixtureOutput(s, readFixtureRow(requests[1]), readFixtureBoundary)},
		{"missing identity record", []byte(readFixtureRow(requests[0]) + readFixtureBoundary)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := s.decodeRead(tc.data, true, requests); !errors.Is(err, wire.ErrRecord) {
				t.Fatalf("err = %v, want ErrRecord", err)
			}
		})
	}
}

func TestRecordRetryReportsSubprocessFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Server) error
	}{
		{"read", func(t *testing.T, s *Server) error {
			t.Helper()

			_, err := s.Sessions(t.Context())

			return err
		}},
		{"list", func(t *testing.T, s *Server) error {
			t.Helper()

			ctx, op, err := s.begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer op.close()

			_, err = s.sessions(ctx, "Server.Sessions", op, ServerIdentity{}, QueryOptions{})

			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := standInServer(t, DefaultLimits(), func(dir string) string {
				return "cd '" + dir + "' || exit 2\n" + `if [ ! -e called ]; then
	: > called
	cat response
	exit 0
fi
printf 'no server running on fixture socket\n' >&2
exit 1
`
			})

			output := "TGO1:1:a\n"
			if tc.name == "read" {
				output = fixtureIdentityRecord(s) + output
			}

			if err := os.WriteFile(
				filepath.Join(dir, "response"),
				[]byte(output),
				0o600,
			); err != nil {
				t.Fatal(err)
			}

			err := tc.run(t, s)
			if !errors.Is(err, ErrNoServer) || outcomeOf(err).Effect == EffectConfirmed {
				t.Fatalf(
					"retry: got %v, effect %v; want ErrNoServer without confirmed effect",
					err,
					outcomeOf(err).Effect,
				)
			}
		})
	}
}

func TestReadRejectsEmptyRequest(t *testing.T) {
	s := localServer(t)

	_, err := s.Read(t.Context(), ReadRequest{
		Sessions: UnavailableValue[QueryOptions](),
		Windows:  UnavailableValue[QueryOptions](),
		Panes:    UnavailableValue[QueryOptions](),
		Clients:  UnavailableValue[QueryOptions](),
	})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("err = %v, want invalid argument", err)
	}
}

func TestDecodeReadWithOptions(t *testing.T) {
	s := localServer(t)

	t.Run("lists plus mixed set, empty, and unset options", func(t *testing.T) {
		req := ReadRequest{
			Sessions:             PresentValue(QueryOptions{}),
			ServerUserOptions:    []string{"@a"},
			GlobalSessionOptions: []string{"@b", "@c"},
		}

		requests, rawSections, _, err := s.buildReadParts(req)
		if err != nil {
			t.Fatal(err)
		}

		sessFields := sessionFixture(s)

		sessVals := make([]string, len(requests[0].fields))
		for i, f := range requests[0].fields {
			sessVals[i] = sessFields[f]
		}

		data := readFixtureOutput(
			s,
			string(wire.EncodeRecord(sessVals)),
			readFixtureBoundary,
			"@a \"hello world\"\n",
			readFixtureBoundary,
			"",
			readFixtureBoundary,
			"@c \"\"\n",
		)

		info, rows, chunks, err := s.decodeReadWithSections(
			data,
			true,
			requests,
			len(rawSections),
			readBoundary,
		)
		if err != nil {
			t.Fatal(err)
		}

		res, err := s.decodeReadResult(
			"Server.Read",
			info,
			req,
			requests,
			rows,
			rawSections,
			chunks,
		)
		if err != nil {
			t.Fatal(err)
		}

		if !res.Server.Identity.sameDaemon(fixtureIdentity(s)) {
			t.Fatalf("identity = %+v, want fixture daemon", res.Server.Identity)
		}

		if len(res.Sessions) != 1 {
			t.Fatalf("sessions = %+v, want 1 session", res.Sessions)
		}

		if got, ok := res.ServerUserOptions["@a"].Get(); !ok || got != "hello world" {
			t.Fatalf("@a = (%q, %v), want (hello world, true)", got, ok)
		}

		if _, ok := res.GlobalSessionOptions["@b"].Get(); ok {
			t.Fatalf("@b should be unavailable")
		}

		if got, ok := res.GlobalSessionOptions["@c"].Get(); !ok || got != "" {
			t.Fatalf("@c = (%q, %v), want (\"\", true)", got, ok)
		}
	})

	t.Run("options only", func(t *testing.T) {
		req := ReadRequest{
			ServerUserOptions:    []string{"@a"},
			GlobalSessionOptions: []string{"@b", "@c"},
		}

		requests, rawSections, _, err := s.buildReadParts(req)
		if err != nil {
			t.Fatal(err)
		}

		data := readFixtureOutput(
			s,
			"@a \"val\"\n",
			readFixtureBoundary,
			"@b \"{\\\"x\\\":1}\"\n",
			readFixtureBoundary,
			"",
		)

		info, rows, chunks, err := s.decodeReadWithSections(
			data,
			true,
			requests,
			len(rawSections),
			readBoundary,
		)
		if err != nil {
			t.Fatal(err)
		}

		res, err := s.decodeReadResult(
			"Server.Read",
			info,
			req,
			requests,
			rows,
			rawSections,
			chunks,
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(res.Sessions) != 0 {
			t.Fatalf("sessions = %+v, want empty", res.Sessions)
		}

		if got, ok := res.GlobalSessionOptions["@b"].Get(); !ok || got != `{"x":1}` {
			t.Fatalf("@b = (%q, %v), want json", got, ok)
		}

		if _, ok := res.GlobalSessionOptions["@c"].Get(); ok {
			t.Fatalf("@c should be unavailable")
		}
	})

	t.Run("rejects invalid user option names", func(t *testing.T) {
		_, err := s.Read(t.Context(), ReadRequest{
			GlobalSessionOptions: []string{"status"},
		})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument", err)
		}
	})

	t.Run("rejects handle from replacement daemon on bound server", func(t *testing.T) {
		boundID := fixtureIdentity(s)
		otherID := boundID
		otherID.PID++

		boundSrv := *s
		boundSrv.bound = &boundID

		foreignSess := Session{h: handle{
			server: s,
			origin: otherID,
			id:     "$1",
			kind:   ObjectKindSession,
		}}

		_, _, _, err := boundSrv.buildReadParts(ReadRequest{
			Options: []OptionReadRequest{{Session: foreignSess, Name: "@a"}},
		})
		if !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("bound buildReadParts err = %v, want ErrInvalidHandle", err)
		}
	})

	t.Run("splits large record-only read requests into chunks", func(t *testing.T) {
		queries := make([]RecordQuery, 0, 50)
		for range 50 {
			queries = append(queries, RecordQuery{
				Kind: ObjectKindPane,
				Fields: []string{
					"pane_id",
					"window_id",
					"session_id",
					"pane_title",
					"pane_current_path",
					"pane_current_command",
					"pane_tty",
					"pane_width",
					"pane_height",
					"pane_left",
					"pane_top",
					"pane_active",
					"history_size",
					"pane_dead",
					"cursor_x",
					"cursor_y",
					"pane_in_mode",
					"pane_mode",
				},
			})
		}

		requests, rawSections, g, err := s.buildReadParts(ReadRequest{Records: queries})
		if err != nil {
			t.Fatal(err)
		}

		chunks, err := s.splitReadChunks(requests, rawSections, readBoundary, g)
		if err != nil {
			t.Fatalf("splitReadChunks: %v", err)
		}

		if len(chunks.extraRequests) == 0 {
			t.Fatalf("expected record requests to split across multiple chunks")
		}

		total := len(chunks.firstRequests)
		for _, extra := range chunks.extraRequests {
			total += len(extra)
		}

		if total != len(queries) {
			t.Fatalf("chunked request count = %d, want %d", total, len(queries))
		}
	})

	t.Run("splitLineBoundary ignores inline substrings", func(t *testing.T) {
		boundary := "TGO-SEC-1:token"
		first := "VAR=\"prefix " + boundary + " suffix\"; export VAR;\n"
		second := "VAR2=\"ok\"; export VAR2;\n"
		data := []byte(first + boundary + "\n" + second)

		sections, ok := splitLineBoundary(data, boundary, 2)
		if !ok {
			t.Fatal("splitLineBoundary failed")
		}

		if string(sections[0]) != first {
			t.Fatalf("section 0 = %q", sections[0])
		}

		if string(sections[1]) != second {
			t.Fatalf("section 1 = %q", sections[1])
		}
	})
}
