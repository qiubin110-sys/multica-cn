//go:build !windows

package worktreemat

import "os/exec"

func hideExecWindow(*exec.Cmd) {}
