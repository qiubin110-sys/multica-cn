package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func replaceFile(target, src string) error {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	var lastErr error
	for attempt := 0; attempt < 30; attempt++ {
		tmp, err := os.CreateTemp(dir, "."+base+".rcedit-*")
		if err != nil {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		tmpName := tmp.Name()
		in, err := os.Open(src)
		if err != nil {
			tmp.Close()
			os.Remove(tmpName)
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_, copyErr := io.Copy(tmp, in)
		in.Close()
		closeErr := tmp.Close()
		if copyErr != nil || closeErr != nil {
			os.Remove(tmpName)
			if copyErr != nil {
				lastErr = copyErr
			} else {
				lastErr = closeErr
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if err := os.Rename(tmpName, target); err != nil {
			os.Remove(tmpName)
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return nil
	}
	return lastErr
}

func main() {
	args := os.Args[1:]
	targetIdx := -1
	for i, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		targetIdx = i
		break
	}
	if targetIdx < 0 {
		fmt.Fprintln(os.Stderr, "rcedit wrapper: target file argument not found")
		os.Exit(1)
	}
	target := args[targetIdx]

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "rcedit wrapper: cannot locate self: %v\n", err)
		os.Exit(1)
	}
	realRcedit := filepath.Join(filepath.Dir(self), "rcedit-real-x64.exe")
	if override := os.Getenv("RCEDIT_REAL_PATH"); override != "" {
		realRcedit = override
	}
	if _, err := os.Stat(realRcedit); err != nil {
		fmt.Fprintf(os.Stderr, "rcedit wrapper: real rcedit not found at %s: %v\n", realRcedit, err)
		os.Exit(1)
	}

	workDir, err := os.MkdirTemp("", "multica-rcedit-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "rcedit wrapper: cannot create temp dir: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(workDir)
	workExe := filepath.Join(workDir, "target.exe")

	var lastOutput string
	for attempt := 1; attempt <= 60; attempt++ {
		if err := copyFile(target, workExe); err != nil {
			lastOutput = err.Error()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		callArgs := make([]string, len(args))
		copy(callArgs, args)
		callArgs[targetIdx] = workExe
		cmd := exec.Command(realRcedit, callArgs...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			if replaceErr := replaceFile(target, workExe); replaceErr != nil {
				fmt.Fprintf(os.Stderr, "rcedit wrapper: replace target failed: %v\n", replaceErr)
				os.Exit(1)
			}
			return
		}
		lastOutput = strings.TrimSpace(string(out))
		if lastOutput == "" {
			lastOutput = err.Error()
		}
		time.Sleep(80 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "rcedit wrapper failed after 60 attempts: %s\n", lastOutput)
	os.Exit(1)
}