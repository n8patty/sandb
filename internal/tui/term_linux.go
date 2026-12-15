//go:build linux

package tui

import (
	"os"
	"syscall"
	"unsafe"
)

type rawTermState struct {
	termios syscall.Termios
}

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&t)),
		0, 0, 0,
	)
	return errno == 0
}

func getTermSize(f *os.File) (int, int) {
	var ws winsize
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
		0, 0, 0,
	)
	if errno != 0 || ws.Col == 0 || ws.Row == 0 {
		return 120, 36
	}
	return int(ws.Col), int(ws.Row)
}

func makeRaw(f *os.File) (*rawTermState, error) {
	var orig syscall.Termios
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&orig)),
		0, 0, 0,
	)
	if errno != 0 {
		return nil, errno
	}

	raw := orig
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0

	_, _, errno = syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TCSETS),
		uintptr(unsafe.Pointer(&raw)),
		0, 0, 0,
	)
	if errno != 0 {
		return nil, errno
	}
	return &rawTermState{termios: orig}, nil
}

func restoreRaw(f *os.File, st *rawTermState) {
	if st == nil {
		return
	}
	_, _, _ = syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TCSETS),
		uintptr(unsafe.Pointer(&st.termios)),
		0, 0, 0,
	)
}
