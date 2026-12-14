//go:build !windows

package client

import (
	"os"
	"os/exec"
	"syscall"
)

// Detach re-runs this binary with args in a new session, so it outlives the
// hook that started it. Output goes to the log file.
func Detach(args []string, log *os.File) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
