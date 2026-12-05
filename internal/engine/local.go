package engine

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	tmpDirName     = "tmp"
	failedName     = ".failed"
	removedName    = ".removed"
	tmpStagePrefix = "stage-"
)

// scanLocal returns the item ids present as directories in dldir (the tmp
// scratch dir and dot-directories such as .meta are not items).
func scanLocal(dldir string) (map[string]struct{}, error) {
	entries, err := os.ReadDir(dldir)
	if err != nil {
		return nil, err
	}
	ids := map[string]struct{}{}
	for _, e := range entries {
		if e.IsDir() && e.Name() != tmpDirName && !strings.HasPrefix(e.Name(), ".") {
			ids[e.Name()] = struct{}{}
		}
	}
	return ids, nil
}

// dirHasFiles has the semantics of the stock engine: an item counts as
// downloaded when its folder holds a non-empty regular file.
func dirHasFiles(dldir, id string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(dldir, id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		st, err := os.Stat(filepath.Join(dldir, id, e.Name()))
		if err != nil {
			return false, err
		}
		if st.Size() > 0 {
			return true, nil
		}
	}
	return false, nil
}

// failedEntry is one line of <dldir>/.failed.
type failedEntry struct {
	ID  string
	At  time.Time
	Err string
}

// failureLog keeps <dldir>/.failed: "id<TAB>RFC3339<TAB>error", one line per
// item, rewritten (not appended) so it only holds items still failing.
type failureLog struct {
	mu    sync.Mutex
	dldir string
	prev  map[string]failedEntry // from the previous run
	cur   map[string]failedEntry // failures of this run
	tried map[string]struct{}    // items that got a result this run (downloaded or failed)

	dirty     bool
	lastFlush time.Time
}

func loadFailureLog(dldir string) (*failureLog, error) {
	f := &failureLog{dldir: dldir, prev: map[string]failedEntry{}, cur: map[string]failedEntry{}, tried: map[string]struct{}{}}
	data, err := os.ReadFile(filepath.Join(dldir, failedName))
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 3)
		if parts[0] == "" {
			continue
		}
		e := failedEntry{ID: parts[0]}
		if len(parts) > 1 {
			e.At, _ = time.Parse(time.RFC3339, parts[1])
		}
		if len(parts) > 2 {
			e.Err = parts[2]
		}
		f.prev[e.ID] = e
	}
	return f, nil
}

// wasFailing reports whether the previous run already listed the item.
func (f *failureLog) wasFailing(id string) bool {
	_, ok := f.prev[id]
	return ok
}

func (f *failureLog) record(id string, at time.Time, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cur[id] = failedEntry{ID: id, At: at, Err: strings.Join(strings.Fields(err.Error()), " ")}
	f.tried[id] = struct{}{}
	f.dirty = true
}

// resolved notes that the item is downloaded (this run or before): it leaves
// the file.
func (f *failureLog) resolved(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.prev[id]; ok {
		f.tried[id] = struct{}{}
		f.dirty = true
	}
}

// FormatFailedLine is one line of .failed. The DOM engine writes the same
// format (a test in package main keeps them identical).
func FormatFailedLine(id string, when time.Time, msg string) string {
	return id + "\t" + when.UTC().Format(time.RFC3339) + "\t" + strings.Join(strings.Fields(msg), " ") + "\n"
}

// flushIfDue rewrites the file at most once a second, so a long streak of
// failures does not rewrite it every time.
func (f *failureLog) flushIfDue(now time.Time) error {
	f.mu.Lock()
	due := f.dirty && now.Sub(f.lastFlush) >= time.Second
	f.mu.Unlock()
	if !due {
		return nil
	}
	return f.flush()
}

// flush rewrites .failed: this run's failures, plus the previous entries of
// items that got no result this run (as in the DOM engine, an entry leaves the
// file when its item is downloaded). The file is removed when empty.
func (f *failureLog) flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirty = false
	f.lastFlush = time.Now()
	entries := map[string]failedEntry{}
	for id, e := range f.prev {
		if _, tried := f.tried[id]; tried {
			continue
		}
		entries[id] = e
	}
	for id, e := range f.cur {
		entries[id] = e
	}
	path := filepath.Join(f.dldir, failedName)
	if len(entries) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	list := make([]failedEntry, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].At.Equal(list[j].At) {
			return list[i].At.Before(list[j].At)
		}
		return list[i].ID < list[j].ID
	})
	var b strings.Builder
	for _, e := range list {
		b.WriteString(FormatFailedLine(e.ID, e.At, e.Err))
	}
	return writeFileAtomic(path, []byte(b.String()), 0o644)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	serr := tmp.Sync() // a power loss must not leave an empty file after the rename
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr, os.Chmod(name, perm)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// sweepScratch removes what an interrupted run left behind: everything in
// <dldir>/tmp (stage directories, stray Chrome downloads), and the temporary
// files of atomic writes at the root and in .meta. Nothing is in flight when
// a run starts.
func sweepScratch(dldir string) error {
	tmp := filepath.Join(dldir, tmpDirName)
	entries, err := os.ReadDir(tmp)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(tmp, e.Name())); err != nil {
			return err
		}
	}
	for _, dir := range []string{dldir, filepath.Join(dldir, ".meta")} {
		es, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range es {
			if !e.IsDir() && strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".tmp") {
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
