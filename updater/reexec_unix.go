//go:build !windows

package updater

import (
	"os"
	"syscall"
)

// SelfReExec replaces the current process with a new execution of the same binary and args.
func SelfReExec() error {
	execPath, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(execPath, os.Args, os.Environ())
}
