//go:build !linux

package tui

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

type rawTermState struct {
	saved string
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func getTermSize(_ *os.File) (int, int) {
	if runtime.GOOS != "windows" {
		cmd := exec.Command("stty", "size")
		cmd.Stdin = os.Stdin
		if out, err := cmd.Output(); err == nil {
			parts := strings.Fields(string(out))
			if len(parts) == 2 {
				rows, err1 := strconv.Atoi(parts[0])
				cols, err2 := strconv.Atoi(parts[1])
				if err1 == nil && err2 == nil && cols > 0 && rows > 0 {
					return cols, rows
				}
			}
		}
	}
	cols, rows := 120, 36
	if s := os.Getenv("COLUMNS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			cols = n
		}
	}
	if s := os.Getenv("LINES"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			rows = n
		}
	}
	return cols, rows
}

func makeRaw(_ *os.File) (*rawTermState, error) {
	if runtime.GOOS == "windows" {
		return nil, os.ErrInvalid
	}
	cmdSave := exec.Command("stty", "-g")
	cmdSave.Stdin = os.Stdin
	saved, err := cmdSave.Output()
	if err != nil {
		return nil, err
	}
	cmdRaw := exec.Command("stty", "raw", "-echo", "-isig", "-ixon", "min", "1", "time", "0")
	cmdRaw.Stdin = os.Stdin
	if err := cmdRaw.Run(); err != nil {
		return nil, err
	}
	return &rawTermState{saved: strings.TrimSpace(string(saved))}, nil
}

func restoreRaw(_ *os.File, st *rawTermState) {
	if st == nil || st.saved == "" {
		return
	}
	cmd := exec.Command("stty", st.saved)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}
