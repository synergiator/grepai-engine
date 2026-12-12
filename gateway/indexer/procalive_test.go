package indexer

import (
	"strconv"
	"syscall"
)

// processAlive reports whether pid still exists. Signal 0 performs the
// existence and permission check without delivering anything, which is the
// only portable way to observe a process that was not this process's child.
func processAlive(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return false
	}
	err = syscall.Kill(n, 0)
	return err == nil || err == syscall.EPERM
}
