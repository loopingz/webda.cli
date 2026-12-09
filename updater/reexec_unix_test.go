//go:build !windows

package updater

import (
	"errors"
	"os"
	"testing"
)

func TestSelfReExecExecsTheExecutable(t *testing.T) {
	previous := execve
	defer func() { execve = previous }()
	exe := fakeExecutable(t)
	withExecutable(t, exe)
	var gotPath string
	var gotArgs []string
	execve = func(path string, args []string, _ []string) error {
		gotPath, gotArgs = path, args
		return errors.New("stub")
	}
	if err := SelfReExec(); err == nil || gotPath != exe || len(gotArgs) != len(os.Args) {
		t.Fatalf("SelfReExec: %v, path %q, args %v", err, gotPath, gotArgs)
	}
}
