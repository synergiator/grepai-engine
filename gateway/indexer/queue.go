package indexer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// QueueItem is one repository waiting for an index pass.
type QueueItem struct {
	Path      string    `json:"path"`
	Reason    string    `json:"reason"`
	Queued    time.Time `json:"queued"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
}

// Queue is the ordered list of pending index passes, head first.
//
// The order is the whole point: a repository a human just asked for has to run
// before the ones a background sweep noticed. The queue is persisted because a
// jump requested while a pass is running would otherwise be lost on restart.
type Queue struct {
	Items []QueueItem `json:"items"`
}

// readQueue loads the queue, returning an empty queue when the file does not
// exist yet.
func readQueue(path string) (*Queue, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &Queue{}, nil
	}
	if err != nil {
		return nil, err
	}
	q := &Queue{}
	if err := json.Unmarshal(raw, q); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return q, nil
}

// writeQueue replaces the queue atomically.
//
// It holds the absolute path of every pending repository, so a partial write
// would drop passes and the loss would look like "nothing indexes any more"
// rather than a corrupt file. The write therefore goes through a temporary
// file in the same directory and a rename, at 0600 like the other state here.
func writeQueue(path string, q *Queue) error {
	if q == nil {
		return fmt.Errorf("writeQueue: nil queue")
	}
	return writeIndexJSON(path, q)
}

func writeIndexJSON(path string, value any) error {
	if path == "" {
		return fmt.Errorf("no index state path configured")
	}
	if err := ensureDirs(path); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".index-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// head returns the next pass to run.
func (q *Queue) head() (QueueItem, bool) {
	if len(q.Items) == 0 {
		return QueueItem{}, false
	}
	return q.Items[0], true
}

// enqueue adds a repository to the tail, returning whether it was newly added.
// reason is one of "discover", "request", "event" or "priority".
//
// Triggers arrive in bursts and from several sources at once, so a repository
// already waiting is left exactly where it is: it keeps its position, its
// attempt count and any error it is carrying. The one exception is a priority
// request, which must not be silently downgraded to the tail.
func (q *Queue) enqueue(path, reason string) bool {
	jump := reason == "priority"
	if _, ok := q.position(path); ok {
		if jump {
			// The item is already queued; the request changes its rank, not
			// the fact that it is queued.
			q.promoteFront(path, reason)
		}
		return false
	}
	if jump {
		q.promoteFront(path, reason)
		return true
	}
	q.Items = append(q.Items, QueueItem{Path: path, Reason: reason, Queued: time.Now()})
	return true
}

// prioritise inserts a repository at the head, or moves it there if it is
// already queued, and reports whether that changed the head.
//
// A jump is recorded with a fresh Queued timestamp because it is a new request
// for the pass, but the attempt count is preserved: the repository is no closer
// to indexing than it was a moment ago.
func (q *Queue) prioritise(path, reason string) bool {
	idx := q.index(path)
	if idx == 0 {
		q.Items[0].Reason = reason
		q.Items[0].Queued = time.Now()
		return false
	}
	q.promoteFront(path, reason)
	return true
}

// remove drops a repository from the queue, returning whether it was there.
func (q *Queue) remove(path string) bool {
	idx := q.index(path)
	if idx < 0 {
		return false
	}
	q.Items = append(q.Items[:idx], q.Items[idx+1:]...)
	return true
}

// deferToTail records a failed attempt and, once the repository has spent
// maxAttempts, moves it behind the rest so one broken checkout cannot block the
// queue. Below that threshold the item stays in place: a transient provider
// error deserves another go before it loses its turn.
func (q *Queue) deferToTail(path string, err error, maxAttempts int) bool {
	idx := q.index(path)
	if idx < 0 {
		return false
	}
	q.Items[idx].Attempts++
	if err != nil {
		q.Items[idx].LastError = err.Error()
	}
	if q.Items[idx].Attempts < maxAttempts {
		return false
	}
	item := q.Items[idx]
	q.Items = append(q.Items[:idx], q.Items[idx+1:]...)
	q.Items = append(q.Items, item)
	return true
}

// position reports the 1-based place of a repository in the queue.
func (q *Queue) position(path string) (int, bool) {
	idx := q.index(path)
	if idx < 0 {
		return 0, false
	}
	return idx + 1, true
}

// index is the 0-based lookup position, or -1 when the path is not queued.
func (q *Queue) index(path string) int {
	for i, item := range q.Items {
		if item.Path == path {
			return i
		}
	}
	return -1
}

// promoteFront lifts the queued item at path to the head with a fresh Queued
// timestamp, inserting it there when it is not queued yet. The attempt count
// and last error travel with an existing item: moving it does not reset its
// failure history.
func (q *Queue) promoteFront(path, reason string) {
	item := QueueItem{Path: path}
	if idx := q.index(path); idx >= 0 {
		item = q.Items[idx]
		q.Items = append(q.Items[:idx], q.Items[idx+1:]...)
	}
	item.Reason = reason
	item.Queued = time.Now()
	q.Items = append([]QueueItem{item}, q.Items...)
}
