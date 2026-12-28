//go:build windows

package daemon

import (
	"os/exec"
	"syscall"
)

// createNewConsole gives the child a console that starts hidden and is
// inherited by its grandchildren. With the daemon detached from any console,
// HideWindow alone still lets shim-spawned processes (cmd.exe, node.exe) pop a
// visible window; a hidden fresh console avoids that flash. Same strategy as
// pkg/agent's hideAgentWindow and processtree's controller.
const createNewConsole = 0x00000010

// hideChildWindow suppresses the console window of a background helper command.
func hideChildWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNewConsole
}