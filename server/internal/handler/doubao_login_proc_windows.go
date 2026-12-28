//go:build windows

package handler

import (
	"os/exec"
	"strconv"
	"syscall"
)

const createNewConsole = 0x00000010

// configureDoubaoLoginCommand hides the Node helper's console window while
// still giving its shim children a hidden console to inherit, so clicking the
// platform login button does not flash a CMD window. The Edge/Chrome window the
// helper launches is a GUI process and stays visible for QR scanning.
func configureDoubaoLoginCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNewConsole,
	}
}

// killDoubaoLoginProcess tears down the Node helper and any browser it spawned.
func killDoubaoLoginProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	configureDoubaoLoginCommand(kill)
	if err := kill.Run(); err != nil {
		_ = cmd.Process.Kill()
	}
}
