//go:build !windows

package agent

import "errors"

func doubaoDPAPIProtect([]byte) ([]byte, error) {
	return nil, errors.New("doubao dpapi is only supported on Windows")
}

func doubaoDPAPIUnprotect([]byte) ([]byte, error) {
	return nil, errors.New("doubao dpapi is only supported on Windows")
}
