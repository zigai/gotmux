//go:build darwin

package tmux

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

const (
	ptyNameBytes   = 128
	defaultPTYCols = 80
	defaultPTYRows = 24
	ptyOutputSpeed = syscall.B4800
)

func openPTY() (*os.File, *os.File, error) {
	masterFD, err := syscall.Open(
		"/dev/ptmx",
		syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC,
		0,
	)
	if err != nil {
		return nil, nil, err
	}

	//nolint:gosec // ioctl TIOCPTYGRANT on Darwin pty master
	if err := ptyIoctl(masterFD, syscall.TIOCPTYGRANT, nil); err != nil {
		_ = syscall.Close(masterFD)
		return nil, nil, err
	}

	//nolint:gosec // ioctl TIOCPTYUNLK on Darwin pty master
	if err := ptyIoctl(masterFD, syscall.TIOCPTYUNLK, nil); err != nil {
		_ = syscall.Close(masterFD)
		return nil, nil, err
	}

	var name [ptyNameBytes]byte
	//nolint:gosec // ioctl writes Darwin 128-byte pty name ABI into this array
	if err := ptyIoctl(masterFD, syscall.TIOCPTYGNAME, unsafe.Pointer(&name[0])); err != nil {
		_ = syscall.Close(masterFD)
		return nil, nil, err
	}

	end := bytes.IndexByte(name[:], 0)
	if end <= 0 {
		_ = syscall.Close(masterFD)
		return nil, nil, invalid("pty slave name")
	}

	slave, err := os.OpenFile(string(name[:end]), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = syscall.Close(masterFD)
		return nil, nil, err
	}

	if err := limitPTYOutputQueue(slave); err != nil {
		_ = syscall.Close(masterFD)
		_ = slave.Close()

		return nil, nil, err
	}

	setTerminalDimensions(slave, defaultPTYCols, defaultPTYRows)

	master := os.NewFile(uintptr(masterFD), "pty-master")

	return master, slave, nil
}

// limitPTYOutputQueue keeps the kernel from corrupting line endings. Darwin derives the output
// high-water mark from the line speed, and at the default 9600 it exceeds the 1024-byte queue. A
// newline expanded by ONLCR into a queue with one free byte then emits its CR twice. The speed does
// not throttle a PTY, and tmux keeps it when it configures the terminal for -CC.
func limitPTYOutputQueue(slave *os.File) error {
	var settings syscall.Termios
	//nolint:gosec // ioctl writes Darwin termios synchronously
	if err := ptyIoctl(int(slave.Fd()), syscall.TIOCGETA, unsafe.Pointer(&settings)); err != nil {
		return err
	}

	settings.Ispeed = ptyOutputSpeed
	settings.Ospeed = ptyOutputSpeed

	//nolint:gosec // ioctl reads Darwin termios synchronously
	return ptyIoctl(int(slave.Fd()), syscall.TIOCSETA, unsafe.Pointer(&settings))
}
