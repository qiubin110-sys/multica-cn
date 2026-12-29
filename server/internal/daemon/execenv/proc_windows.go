//go:build windows

package execenv

import (
	"os/exec"
	"syscall"
)

// createNewConsole gives the child its own hidden console. Preparation
// normally inherits the hidden console from the isolated helper process, but
// some preparation paths and tests run in the daemon process itself, which is
// detached and has no console to inherit — Git and the mklink cmd.exe shim
// would otherwise allocate a visible one.
const execCreateNewConsole = 0x00000010

func hideExecWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= execCreateNewConsole
}
