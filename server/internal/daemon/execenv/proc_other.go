//go:build !windows

package execenv

import "os/exec"

func hideExecWindow(*exec.Cmd) {}
