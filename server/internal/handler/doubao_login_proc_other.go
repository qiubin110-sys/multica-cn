//go:build !windows

package handler

import "os/exec"

func configureDoubaoLoginCommand(*exec.Cmd) {}

func killDoubaoLoginProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
