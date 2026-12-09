//go:build !windows

package updater

import (
	"os"
	"syscall"
)

// execve is replaced by tests: a successful exec would replace the test process.
var execve = syscall.Exec

// SelfReExec replaces the current process with a new execution of the same binary and args.
func SelfReExec() error {
	execPath, err := osExecutable()
	if err != nil {
		return err
	}
	return execve(execPath, os.Args, os.Environ())
}
