// The package as a whole is Linux-only: watch.go uses unguarded inotify
// constants from syscall, so nothing here needs a build tag of its own.

package indexer

import (
	"os"
	"syscall"
)

// withProcessGroup starts the child in its own process group, so a signal
// aimed at the group reaches every helper grepai spawned and never reaches
// this process.
//
// It takes the attributes to extend rather than returning a fresh value, and
// that is deliberate. SysProcAttr is a single field on the command: two
// assignments do not combine, the second silently wins. The ownership pass
// sets Credential on the same field, so a plain `processGroupAttr()` here
// reverted the group kill the moment the two branches met - the merge was
// textually clean and the regression was invisible until a test ran. Composing
// makes the combination the only way to write it.
func withProcessGroup(base *syscall.SysProcAttr) *syscall.SysProcAttr {
	if base == nil {
		base = &syscall.SysProcAttr{}
	}
	base.Setpgid = true
	return base
}

// killProcessGroup kills the child's entire process group. Fall back to the
// process alone when the group is not addressable yet (the child failed to
// start, so there is no pgid to signal).
func killProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		return p.Kill()
	}
	return nil
}
