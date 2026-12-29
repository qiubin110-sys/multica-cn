//go:build windows

package worktreemat

import (
	"os/exec"
	"syscall"
)

// createNewConsole gives the child its own hidden console. The daemon runs
// detached without a console, so HideWindow alone would still let Git or the
// mklink cmd.exe shim allocate a visible one while materializing a worktree.
const createNewConsole = 0x00000010

func hideExecWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNewConsole
}
