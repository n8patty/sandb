//go:build !linux

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

type termState struct {
	saved string
}

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func getTermWidth(_ *os.File) int {
	if cols := os.Getenv("COLUMNS"); cols != "" {
		if n, err := strconv.Atoi(cols); err == nil && n > 0 {
			return n
		}
	}
	if runtime.GOOS != "windows" {
		out, err := exec.Command("stty", "size").Output()
		if err == nil {
			parts := strings.Fields(string(out))
			if len(parts) == 2 {
				if n, err := strconv.Atoi(parts[1]); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return 80
}

func enableRawMode(_ *os.File) (*termState, error) {
	if runtime.GOOS == "windows" {
		return nil, os.ErrInvalid
	}
	cmdSave := exec.Command("stty", "-g")
	cmdSave.Stdin = os.Stdin
	saved, err := cmdSave.Output()
	if err != nil {
		return nil, err
	}
	cmdRaw := exec.Command("stty", "-icanon", "-echo", "-isig", "-ixon", "-icrnl", "min", "1", "time", "0")
	cmdRaw.Stdin = os.Stdin
	if err := cmdRaw.Run(); err != nil {
		return nil, err
	}
	return &termState{saved: strings.TrimSpace(string(saved))}, nil
}

func restoreTermMode(_ *os.File, st *termState) {
	if st == nil || st.saved == "" {
		return
	}
	cmd := exec.Command("stty", st.saved)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}
