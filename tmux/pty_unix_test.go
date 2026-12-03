//go:build linux || darwin

package tmux

import (
	"bytes"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPTYKeepsLineEndingsWhenOutputQueueFills(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})

	fd := int(slave.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}

	if err := master.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	buffer := make([]byte, 4096)

	for size := 1000; size <= 1030; size++ {
		text := strings.Repeat("a", size)
		pending := []byte(text + "\n")

		var got []byte

		for !bytes.HasSuffix(got, []byte("\n")) {
			for len(pending) > 0 {
				n, err := syscall.Write(fd, pending)
				if errors.Is(err, syscall.EAGAIN) {
					break
				}

				if err != nil {
					t.Fatal(err)
				}

				pending = pending[n:]
			}

			n, err := master.Read(buffer)
			if err != nil {
				t.Fatalf("read %d-byte line after %d bytes: %v", size, len(got), err)
			}

			got = append(got, buffer[:n]...)
		}

		if string(got) != text+"\r\n" {
			t.Fatalf("%d-byte line ended with %q, want %q", size, got[size:], "\r\n")
		}
	}
}
