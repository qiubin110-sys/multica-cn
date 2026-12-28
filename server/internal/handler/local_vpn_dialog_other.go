//go:build !windows

package handler

import "os"

func pickLocalVPNExecutable() (string, error) {
	return "", os.ErrNotExist
}
