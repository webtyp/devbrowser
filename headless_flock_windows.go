//go:build windows

package devbrowser

import (
	"os"
	"syscall"
)

func flockExclusive(_ *os.File) error { return nil }
func flockTryExclusive(_ *os.File) bool { return true }
func flockUnlock(_ *os.File) {}
func detachSysProcAttr() *syscall.SysProcAttr { return nil }
