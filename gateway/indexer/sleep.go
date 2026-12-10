package indexer

import "time"

// sleepBriefly waits a short interval, returning false if the process is
// shutting down. It keeps the inotify read loop from spinning on EAGAIN
// without making shutdown wait for a long sleep.
func sleepBriefly(done <-chan struct{}) bool {
	select {
	case <-done:
		return false
	case <-time.After(150 * time.Millisecond):
		return true
	}
}
