//go:build !windows

package daemon

import "os/exec"

// hideChildWindow is a no-op on non-Windows platforms.
func hideChildWindow(cmd *exec.Cmd) {}