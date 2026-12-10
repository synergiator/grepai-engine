package indexer

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

// Watcher emits a signal when something under a root suggests a repository may
// have appeared or disappeared.
//
// It deliberately does far less than a real file watcher: it watches each
// root's directories for directory-level create/move/delete events and never
// looks at file contents. Reconcile is what decides whether anything changed,
// and it costs one walk. That keeps the event path from needing to understand
// git at all, and means a missed event degrades to "noticed at the next
// periodic reconcile" rather than "never indexed".
type Watcher struct {
	roots  []string
	// fdMu guards fd alone. Close runs from the service's shutdown path while
	// Loop may be inside a read, so the descriptor must not be read and
	// written concurrently.
	fdMu   sync.Mutex
	fd     int
	wds    map[int]string
	mu     sync.Mutex
	signal chan struct{}
}

// descriptor returns the inotify fd, or -1 once closed.
func (w *Watcher) descriptor() int {
	w.fdMu.Lock()
	defer w.fdMu.Unlock()
	return w.fd
}

// watchMask is what constitutes "a directory appeared or vanished".
const watchMask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM |
	syscall.IN_MOVED_TO | syscall.IN_ONLYDIR

// NewWatcher watches the directories that CONTAIN repositories, stopping at
// each repository root.
//
// That is the whole set the indexer needs: it only has to notice a repository
// appearing or disappearing, and both events fire on the watched parent.
// Descending into repositories instead watches every directory of every
// project - measured 2026-12-09 at 44,950 for one root against a 65,536
// kernel limit, which starved 36,536 directories of watches and made the fast
// path useless. Stopping at repository roots needs 1,144 for the same root,
// a 40x reduction, and is exactly the same information.
//
// A directory that cannot be watched is skipped with a log line rather than
// stopping the watcher: a permission problem in one subtree must not disable
// the fast path for the whole tree.
func NewWatcher(roots []string, exclude []string) (*Watcher, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	w := &Watcher{roots: roots, fd: fd, wds: map[int]string{}, signal: make(chan struct{}, 1)}

	excluded := make(map[string]bool, len(exclude))
	for _, d := range exclude {
		excluded[d] = true
	}
	skipped := 0
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if excluded[d.Name()] {
				return filepath.SkipDir
			}
			// A repository root is watched like any directory, so its removal
			// is noticed, but it is not descended into: its internals are the
			// reconcile's business, not the event path's.
			if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
				w.addWatch(fd, path, &skipped)
				return filepath.SkipDir
			}
			w.addWatch(fd, path, &skipped)
			return nil
		})
		if err != nil {
			log.Printf("indexer: watch %s: %v", root, err)
		}
	}
	if skipped > 0 {
		log.Printf("indexer: %d directories could not be watched; periodic reconcile covers them", skipped)
	}

	w.mu.Lock()
	n := len(w.wds)
	w.mu.Unlock()
	log.Printf("indexer: watching %d directories under %v", n, roots)
	return w, nil
}

// addWatch records one directory, counting rather than failing when the kernel
// refuses it.
func (w *Watcher) addWatch(fd int, path string, skipped *int) {
	wd, err := syscall.InotifyAddWatch(fd, path, watchMask)
	if err != nil {
		*skipped++
		return
	}
	w.mu.Lock()
	w.wds[wd] = path
	w.mu.Unlock()
}

// Events returns the channel a reconcile loop selects on. It is buffered with
// one slot and never blocks: a burst collapses into a single reconcile, which
// is what the debounce in the loop is for.
func (w *Watcher) Events() <-chan struct{} { return w.signal }

// Loop consumes inotify events until ctx is cancelled.
func (w *Watcher) Loop(done <-chan struct{}) {
	buf := make([]byte, 64*1024)
	for {
		select {
		case <-done:
			return
		default:
		}
		fd := w.descriptor()
		if fd < 0 {
			return
		}
		n, err := syscall.Read(fd, buf)
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EINTR {
				// Nothing pending. A short sleep keeps this loop from spinning
				// while staying responsive to a fresh event.
				if !sleepBriefly(done) {
					return
				}
				continue
			}
			log.Printf("indexer: inotify read: %v", err)
			return
		}
		w.consume(buf[:n])
	}
}

// consume parses inotify events and signals on the first one that could mean a
// directory came or went. Reading the event stream to the end is necessary
// even when signalling stops early, or the kernel queue fills.
func (w *Watcher) consume(buf []byte) {
	const headerSize = syscall.SizeofInotifyEvent
	for offset := 0; offset+headerSize <= len(buf); {
		ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
		nameLen := int(ev.Len)
		name := ""
		if nameLen > 0 {
			start := offset + headerSize
			end := start + nameLen
			if end > len(buf) {
				break
			}
			raw := buf[start:end]
			// Name is NUL-terminated and padded; trim at the first NUL.
			for i, b := range raw {
				if b == 0 {
					raw = raw[:i]
					break
				}
			}
			name = string(raw)
		}
		if ev.Mask&syscall.IN_IGNORED != 0 {
			w.mu.Lock()
			delete(w.wds, int(ev.Wd))
			w.mu.Unlock()
		}
		if ev.Mask&(syscall.IN_CREATE|syscall.IN_DELETE|syscall.IN_MOVED_FROM|syscall.IN_MOVED_TO) != 0 {
			// A new directory is worth watching immediately, so a repository
			// created and populated in one go is noticed as it grows.
			if ev.Mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 && name != "" {
				w.mu.Lock()
				parent, ok := w.wds[int(ev.Wd)]
				w.mu.Unlock()
				if ok {
					w.watchNewDir(filepath.Join(parent, name))
				}
			}
			w.notify()
		}
		offset += headerSize + nameLen
	}
}

// watchNewDir adds a watch for a directory just created, covering the
// repository-in-one-go case without waiting for the next full walk.
func (w *Watcher) watchNewDir(path string) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return
	}
	fd := w.descriptor()
	if fd < 0 {
		return
	}
	wd, err := syscall.InotifyAddWatch(fd, path, watchMask)
	if err != nil {
		return
	}
	w.mu.Lock()
	w.wds[wd] = path
	w.mu.Unlock()
}

func (w *Watcher) notify() {
	select {
	case w.signal <- struct{}{}:
	default: // already pending; one reconcile covers all of it
	}
}

// Close releases the inotify instance.
func (w *Watcher) Close() error {
	w.fdMu.Lock()
	defer w.fdMu.Unlock()
	if w.fd < 0 {
		return nil
	}
	err := syscall.Close(w.fd)
	w.fd = -1
	return err
}
