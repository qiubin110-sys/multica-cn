//go:build windows

package agent

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

type doubaoDataBlob struct {
	size uint32
	data *byte
}

var (
	doubaoCrypt32            = syscall.NewLazyDLL("crypt32.dll")
	doubaoKernel32           = syscall.NewLazyDLL("kernel32.dll")
	doubaoProcCryptProtect   = doubaoCrypt32.NewProc("CryptProtectData")
	doubaoProcCryptUnprotect = doubaoCrypt32.NewProc("CryptUnprotectData")
	doubaoProcLocalFree      = doubaoKernel32.NewProc("LocalFree")
)

const doubaoCRYPTPROTECTUIForbidden = 0x1

func doubaoDPAPIProtect(plain []byte) ([]byte, error) {
	return doubaoDPAPICall(doubaoProcCryptProtect, plain)
}

func doubaoDPAPIUnprotect(sealed []byte) ([]byte, error) {
	return doubaoDPAPICall(doubaoProcCryptUnprotect, sealed)
}

// doubaoDPAPICall invokes CryptProtectData / CryptUnprotectData with the
// current-user scope and CRYPTPROTECT_UI_FORBIDDEN, mirroring the reference
// helper's DPAPI blob shape. The out buffer is owned by LocalAlloc and must be
// released with LocalFree.
func doubaoDPAPICall(proc *syscall.LazyProc, input []byte) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New("doubao dpapi: empty input")
	}
	inBlob := doubaoDataBlob{size: uint32(len(input)), data: &input[0]}
	var outBlob doubaoDataBlob
	r1, _, callErr := proc.Call(
		uintptr(unsafe.Pointer(&inBlob)),
		0,
		0,
		0,
		0,
		uintptr(doubaoCRYPTPROTECTUIForbidden),
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r1 == 0 {
		if errno, ok := callErr.(syscall.Errno); ok && errno != 0 {
			return nil, fmt.Errorf("doubao dpapi: %w", errno)
		}
		return nil, errors.New("doubao dpapi: call failed")
	}
	if outBlob.data == nil || outBlob.size == 0 {
		return []byte{}, nil
	}
	defer doubaoProcLocalFree.Call(uintptr(unsafe.Pointer(outBlob.data)))
	out := make([]byte, outBlob.size)
	copy(out, unsafe.Slice(outBlob.data, outBlob.size))
	return out, nil
}
