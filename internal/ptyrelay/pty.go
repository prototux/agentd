package ptyrelay

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// openPTY opens a new pseudo-terminal pair: the master side, and the path of the slave side.
// Linux only (/dev/ptmx, TIOCSPTLCK, TIOCGPTN); the standard library has no openpty.
func openPTY() (*os.File, string, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}
	var unlock int32
	if err := ioctl(master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); err != nil {
		master.Close()
		return nil, "", fmt.Errorf("unlockpt: %w", err)
	}
	var n uint32
	if err := ioctl(master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); err != nil {
		master.Close()
		return nil, "", fmt.Errorf("ptsname: %w", err)
	}
	return master, fmt.Sprintf("/dev/pts/%d", n), nil
}

func ioctl(fd, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

type winsize struct{ rows, cols, x, y uint16 }

// copySize gives the pty the size of the user's terminal (no-op when from is not a terminal).
func copySize(from, to *os.File) {
	var ws winsize
	if ioctl(from.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))) == nil {
		_ = ioctl(to.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	}
}

// makeRaw puts a terminal in raw mode, as cfmakeraw(3) does, and returns how to restore it; ok is
// false when f is not a terminal.
func makeRaw(f *os.File) (restore func(), ok bool) {
	var old syscall.Termios
	if ioctl(f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&old))) != nil {
		return func() {}, false
	}
	t := old
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB
	t.Cflag |= syscall.CS8
	t.Cc[syscall.VMIN], t.Cc[syscall.VTIME] = 1, 0
	if ioctl(f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&t))) != nil {
		return func() {}, false
	}
	return func() { _ = ioctl(f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&old))) }, true
}
