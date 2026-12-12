//go:build integration

package test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zigai/gotmux/tmux"
)

func TestIntegrationAutomaticBufferExcludesNamedBuffers(t *testing.T) {
	server, _, ctx := apiFixture(t)
	if err := server.WriteBuffer(ctx, tmux.AutomaticBuffer(), []byte("automatic")); err != nil {
		t.Fatal(err)
	}

	named, err := tmux.NamedBuffer("explicit")
	if err != nil {
		t.Fatal(err)
	}

	for _, value := range []string{"named first", "named modified"} {
		if err := server.WriteBuffer(ctx, named, []byte(value)); err != nil {
			t.Fatal(err)
		}

		got, err := server.ReadBuffer(ctx, tmux.AutomaticBuffer())
		if err != nil || string(got) != "automatic" {
			t.Fatalf("automatic stack after named write = %q, %v", got, err)
		}
	}
}

func TestIntegrationBufferNamesCannotInjectNotifications(t *testing.T) {
	server, session, ctx := apiFixture(t)
	connection := apiControl(t, ctx, server, session)
	stream := controlEvents(t, ctx, connection)

	const name = "buffer é"
	if err := server.SetBuffer(ctx, name, []byte("original")); err != nil {
		t.Fatal(err)
	}

	awaitBufferNotification(t, ctx, stream, name)

	for _, invalidName := range []string{"buffer\nbroken", "buffer\rbroken", "buffer\n%exit"} {
		for _, err := range []error{
			server.SetBuffer(ctx, invalidName, []byte("changed")),
			server.RenameBuffer(ctx, name, invalidName),
		} {
			operationErr, ok := errors.AsType[*tmux.OperationError](err)
			if !errors.Is(err, tmux.ErrInvalidArgument) || !ok ||
				operationErr.Outcome.Effect != tmux.EffectNotSent {
				t.Fatalf("invalid buffer name %q: %v", invalidName, err)
			}
		}
	}

	buffer, err := tmux.NamedBuffer(name)
	if err != nil {
		t.Fatal(err)
	}

	got, err := server.ReadBuffer(ctx, buffer)
	if err != nil || string(got) != "original" {
		t.Fatalf("rejected buffer mutation changed state: %q, %v", got, err)
	}

	if _, err := connection.Server().Panes(ctx); err != nil {
		t.Fatalf("buffer notifications broke control: %v", err)
	}
}

func awaitBufferNotification(
	t *testing.T,
	ctx context.Context,
	stream *tmux.EventStream,
	name string,
) {
	t.Helper()

	for {
		event, err := stream.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}

		if got, ok := event.(tmux.PasteBufferChangedEvent); ok && got.Name == name {
			break
		}
	}
}

func TestIntegrationBufferFiles(t *testing.T) {
	server, _, ctx := apiFixture(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "source ; #{pane_id}")
	destination := filepath.Join(dir, "saved ; #{pane_id}")

	want := []byte("\x00\xff\r\n;#{pane_id}\"'")
	if err := os.WriteFile(source, want, 0o600); err != nil {
		t.Fatal(err)
	}

	buffer, err := tmux.NamedBuffer("file-buffer")
	if err != nil {
		t.Fatal(err)
	}

	if err := server.LoadBufferFile(ctx, buffer, source); err != nil {
		t.Fatal(err)
	}

	got, err := server.ReadBuffer(ctx, buffer)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("loaded bytes: %q, %v", got, err)
	}

	if err := server.SaveBufferFile(ctx, buffer, destination, false); err != nil {
		t.Fatal(err)
	}

	assertFileBytes(t, destination, want)

	if err := server.SaveBufferFile(ctx, buffer, destination, true); err != nil {
		t.Fatal(err)
	}

	assertFileBytes(t, destination, bytes.Repeat(want, 2))

	if err := server.SaveBufferFile(ctx, buffer, destination, false); err != nil {
		t.Fatal(err)
	}

	assertFileBytes(t, destination, want)
}

func TestIntegrationControlBufferFilesResolveRelativeToConfigDir(t *testing.T) {
	ctx := integrationContext(t)
	root := shortTempDir(t)
	daemonDir := filepath.Join(root, "daemon")
	clientDir := filepath.Join(root, "client")

	for _, dir := range []string{daemonDir, clientDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(
		filepath.Join(daemonDir, "rel.txt"),
		[]byte("FROM-DAEMON\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(clientDir, "rel.txt"),
		[]byte("FROM-CLIENT\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(root, "s")

	daemonSrv, err := tmux.New(tmux.Config{
		Binary:     os.Getenv("TMUX_TEST_BINARY"),
		SocketPath: sock,
		ConfigFile: "/dev/null",
		Env:        testEnvironment(root),
		Dir:        daemonDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	sess, err := daemonSrv.NewSession(ctx, tmux.NewSessionOptions{Name: "bufs"})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = daemonSrv.Kill(context.Background()) })

	clientSrv, err := tmux.New(tmux.Config{
		Binary:     os.Getenv("TMUX_TEST_BINARY"),
		SocketPath: sock,
		ConfigFile: "/dev/null",
		Env:        testEnvironment(root),
		Dir:        clientDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	conn, err := clientSrv.OpenControl(ctx, sess.ID(), tmux.ControlOptions{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	buf, err := tmux.NamedBuffer("rel-buf")
	if err != nil {
		t.Fatal(err)
	}

	if err := conn.Server().LoadBufferFile(ctx, buf, "rel.txt"); err != nil {
		t.Fatal(err)
	}

	got, err := clientSrv.ReadBuffer(ctx, buf)
	if err != nil || string(got) != "FROM-CLIENT\n" {
		t.Fatalf("control LoadBufferFile(rel.txt) = %q, %v; want %q", got, err, "FROM-CLIENT\n")
	}

	if err := conn.Server().SaveBufferFile(ctx, buf, "saved-rel.txt", false); err != nil {
		t.Fatal(err)
	}

	assertFileBytes(t, filepath.Join(clientDir, "saved-rel.txt"), []byte("FROM-CLIENT\n"))

	if _, err := os.Stat(
		filepath.Join(daemonDir, "saved-rel.txt"),
	); !errors.Is(
		err,
		os.ErrNotExist,
	) {
		t.Fatalf("control SaveBufferFile wrote into daemon dir: %v", err)
	}
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("%s bytes = %q, want %q", path, got, want)
	}
}

func TestIntegrationBufferPaste(t *testing.T) {
	server, session, ctx := apiFixture(t)
	dir := t.TempDir()
	script := `: > "$1/ready"
IFS= read -r line
printf '%s' "$line" > "$1/pending"
mv "$1/pending" "$1/result"
IFS= read -r hold`

	var window tmux.NewWindowOptions

	window.Program = tmux.Exec("/bin/sh", "-c", script, "receiver", dir)

	link, err := session.NewWindow(ctx, window)
	if err != nil {
		t.Fatal(err)
	}

	pane, err := link.Window().ActivePane(ctx)
	if err != nil {
		t.Fatal(err)
	}

	awaitFile(t, ctx, filepath.Join(dir, "ready"))

	buffer, err := tmux.NamedBuffer("paste-buffer")
	if err != nil {
		t.Fatal(err)
	}

	const literal = "paste ; #{pane_id} $() ' \\"
	if err := server.WriteBuffer(ctx, buffer, []byte(literal+"\n")); err != nil {
		t.Fatal(err)
	}

	var options tmux.PasteOptions

	options.Delete = true
	if err := pane.PasteBuffer(ctx, buffer, options); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "result")
	awaitFile(t, ctx, path)
	assertFileBytes(t, path, []byte(literal))

	if _, err := server.ReadBuffer(ctx, buffer); !errors.Is(err, tmux.ErrNotFound) {
		if failure, ok := errors.AsType[*tmux.CommandError](err); ok {
			t.Logf("tmux stderr: %q", failure.Result.Stderr)
		}

		t.Fatalf("paste did not delete buffer: %v", err)
	}
}

func awaitFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	awaitObservation(t, ctx, path, func() bool {
		_, err := os.Stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		return err == nil
	})
}

func TestIntegrationPipeLifecycle(t *testing.T) {
	_, session, ctx := apiFixture(t)
	dir, pane := outputProducer(t, ctx, session)

	path := filepath.Join(dir, "pipe")

	var pipe tmux.PipeOptions

	pipe.Output = true
	if err := pane.Pipe(ctx, "cat > '"+path+"'", pipe); err != nil {
		t.Fatal(err)
	}

	if err := pane.Submit(ctx, "before-stop"); err != nil {
		t.Fatal(err)
	}

	awaitObservation(t, ctx, "pipe output", func() bool {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		return bytes.Contains(data, []byte("OUTPUT:before-stop"))
	})

	if err := pane.StopPipe(ctx); err != nil {
		t.Fatal(err)
	}

	if value, err := pane.Format(ctx, "#{pane_pipe}"); err != nil || string(value) != "0" {
		t.Fatalf("pipe still active: %q, %v", value, err)
	}

	if err := pane.Submit(ctx, "after-stop"); err != nil {
		t.Fatal(err)
	}

	awaitPaneTitle(t, ctx, pane, "after-stop")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(data, []byte("after-stop")) {
		t.Fatalf("stopped pipe received output: %q", data)
	}
}

func TestIntegrationPipeInputDirection(t *testing.T) {
	server, _, ctx := apiFixture(t)
	dir := t.TempDir()

	panes, err := server.Panes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("failed to get server panes: %v", err)
	}

	pane := panes[0].Handle()
	targetFile := filepath.Join(dir, "input_received.txt")

	if err := pane.SendText(ctx, "cat > "+targetFile+"\n"); err != nil {
		t.Fatalf("SendText failed: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	// G101 false positive: a marker the piped script echoes, not a credential.
	token := "TGO_PIPE_INPUT_TOKEN_12345"

	script := "echo " + token
	if err := pane.Pipe(ctx, script, tmux.PipeOptions{Input: true}); err != nil {
		t.Fatalf("pane.Pipe with Input:true failed: %v", err)
	}

	time.Sleep(300 * time.Millisecond)

	_ = pane.StopPipe(ctx)

	_ = pane.SendKeys(ctx, "C-d")

	awaitFile(t, ctx, targetFile)

	data, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte(token)) {
		t.Fatalf("expected %q in %s, got %q", token, targetFile, string(data))
	}
}

func awaitPaneTitle(t *testing.T, ctx context.Context, pane tmux.Pane, title string) {
	t.Helper()
	awaitObservation(t, ctx, "pane title "+title, func() bool {
		info, err := pane.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}

		return info.Title == title
	})
}

func outputProducer(t *testing.T, ctx context.Context, session tmux.Session) (string, tmux.Pane) {
	t.Helper()
	dir := t.TempDir()
	script := `: > "$1/ready"
while IFS= read -r line; do
 printf 'OUTPUT:%s\n\033]2;%s\007' "$line" "$line"
done`

	var options tmux.NewWindowOptions

	options.Program = tmux.Exec("/bin/sh", "-c", script, "producer", dir)

	link, err := session.NewWindow(ctx, options)
	if err != nil {
		t.Fatal(err)
	}

	pane, err := link.Window().ActivePane(ctx)
	if err != nil {
		t.Fatal(err)
	}

	awaitFile(t, ctx, filepath.Join(dir, "ready"))

	return dir, pane
}

// TestIntegrationLoadBufferStdinAndFlags verifies that raw RunWith executing "load-buffer -"
// with flags like -b and -w loads arbitrary binary data including NUL bytes into a paste buffer,
// while preserving WriteBuffer's documented replacement contract (rejecting zero-length buffer data).
func TestIntegrationLoadBufferStdinAndFlags(t *testing.T) {
	server, _, ctx := apiFixture(t)

	wantBytes := []byte("binary\x00data\x01\x02\xff\xfe\r\n\x00trailing")
	assertStdinLoad(t, ctx, server, "r3-bin-buf", wantBytes)

	assertStdinLoad(t, ctx, server, "r3-clip-buf", wantBytes, "-w")

	// 3. Verify WriteBuffer's documented contract: zero-length data is rejected with ErrUnsupported
	// and outcome is EffectNotSent (do not change empty WriteBuffer into a misleading success).
	bEmpty, err := tmux.NamedBuffer("r3-empty-buf")
	if err != nil {
		t.Fatalf("NamedBuffer failed: %v", err)
	}

	for _, data := range [][]byte{nil, {}} {
		if err := server.WriteBuffer(ctx, bEmpty, data); !errors.Is(err, tmux.ErrUnsupported) {
			t.Fatalf("expected ErrUnsupported for WriteBuffer with %#v, got %v", data, err)
		}
	}
}

func assertStdinLoad(
	t *testing.T,
	ctx context.Context,
	server *tmux.Server,
	name string,
	data []byte,
	flags ...string,
) {
	t.Helper()

	args := append(append([]string{}, flags...), "-b", name, "-")

	loadCmd, err := tmux.NewCommand("load-buffer", args...)
	if err != nil {
		t.Fatalf("NewCommand failed: %v", err)
	}

	if _, err := server.RunWith(ctx, loadCmd, tmux.RunOptions{Input: data}); err != nil {
		t.Fatalf("RunWith load-buffer %q failed: %v", args, err)
	}

	if got := bufferContent(t, ctx, server, name); !bytes.Equal(got, data) {
		t.Fatalf("load-buffer %q: got %q, want %q", args, got, data)
	}
}

func TestIntegrationBufferRenameAndPaste(t *testing.T) {
	server, session, ctx := apiFixture(t)

	panes, err := session.Panes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("failed to query panes for session: %v", err)
	}

	pane := panes[0]

	if err := server.SetBufferWith(
		ctx,
		"test-buf-original",
		[]byte("rename test content"),
		tmux.SetBufferOptions{Append: false},
	); err != nil {
		t.Fatalf("SetBufferWith failed: %v", err)
	}

	if err := server.RenameBuffer(ctx, "test-buf-original", "test-buf-renamed"); err != nil {
		t.Fatalf("RenameBuffer failed: %v", err)
	}

	if data := bufferContent(
		t,
		ctx,
		server,
		"test-buf-renamed",
	); string(
		data,
	) != "rename test content" {
		t.Fatalf("unexpected content after RenameBuffer: %q", data)
	}

	assertBufferAbsent(t, ctx, server, "test-buf-original")

	bufAppend := "test-buf-append"
	if err := server.SetBufferWith(
		ctx,
		bufAppend,
		[]byte("part1"),
		tmux.SetBufferOptions{Append: false},
	); err != nil {
		t.Fatalf("SetBufferWith initial failed: %v", err)
	}

	if err := server.SetBufferWith(
		ctx,
		bufAppend,
		[]byte("part2"),
		tmux.SetBufferOptions{Append: true},
	); err != nil {
		t.Fatalf("SetBufferWith append failed: %v", err)
	}

	if appData := bufferContent(t, ctx, server, bufAppend); string(appData) != "part1part2" {
		t.Fatalf("unexpected content after append: %q", appData)
	}

	bufPaste := "test-buf-paste"
	if err := server.SetBufferWith(
		ctx,
		bufPaste,
		[]byte("echo paste_success\n"),
		tmux.SetBufferOptions{Append: false},
	); err != nil {
		t.Fatalf("SetBufferWith for paste failed: %v", err)
	}

	if err := pane.Handle().PasteWith(ctx, tmux.PasteOptions{
		Buffer:         bufPaste,
		Delete:         true,
		BracketedPaste: false,
		StripNewlines:  false,
		Separator:      "",
	}); err != nil {
		t.Fatalf("PasteWith failed: %v", err)
	}

	assertBufferAbsent(t, ctx, server, bufPaste)
}

func bufferContent(t *testing.T, ctx context.Context, server *tmux.Server, name string) []byte {
	t.Helper()

	buffer, err := tmux.NamedBuffer(name)
	if err != nil {
		t.Fatalf("NamedBuffer(%q) failed: %v", name, err)
	}

	data, err := server.ReadBuffer(ctx, buffer)
	if err != nil {
		t.Fatalf("ReadBuffer(%q) failed: %v", name, err)
	}

	return data
}

func assertBufferAbsent(t *testing.T, ctx context.Context, server *tmux.Server, name string) {
	t.Helper()

	buffer, err := tmux.NamedBuffer(name)
	if err != nil {
		t.Fatalf("NamedBuffer(%q) failed: %v", name, err)
	}

	if _, err := server.ReadBuffer(ctx, buffer); err == nil {
		t.Fatalf("buffer %q still exists", name)
	}
}

func TestIntegrationPipeScriptReachesShellLiterally(t *testing.T) {
	_, session, ctx := apiFixture(t)
	dir, pane := outputProducer(t, ctx, session)

	path := filepath.Join(dir, "literal")
	script := `x=a/b/c; printf '%s %s\n' "${x##*/}" 'x#{pane_id}y %s %%' > '` + path + `.tmp'` +
		` && mv '` + path + `.tmp' '` + path + `'`

	if err := pane.Pipe(ctx, script, tmux.PipeOptions{}); err != nil {
		t.Fatal(err)
	}

	awaitFile(t, ctx, path)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := string(data), "c x#{pane_id}y %s %%\n"; got != want {
		t.Fatalf("pipe script wrote %q, want %q", got, want)
	}
}
