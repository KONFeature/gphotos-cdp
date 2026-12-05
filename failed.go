package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const failedFileName = ".failed"

type failedEntry struct {
	when time.Time
	msg  string
}

// failedList is <dldir>/.failed: the items that were skipped because they
// failed, one line each (item id, timestamp, error). Lines are appended while
// the run goes on, and the file is rewritten at the end of the run with the
// items that still fail, once each.
type failedList struct {
	mu      sync.Mutex
	dir     string
	entries map[string]failedEntry
	before  map[string]struct{} // ids listed by a previous run (read once, at start)
}

func formatFailedLine(id string, when time.Time, msg string) string {
	return fmt.Sprintf("%s\t%s\t%s\n", id, when.UTC().Format(time.RFC3339), strings.Join(strings.Fields(msg), " "))
}

// parseFailed reads the content of a .failed file. The last line of an item wins.
func parseFailed(data []byte) map[string]failedEntry {
	entries := make(map[string]failedEntry)
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if strings.TrimSpace(parts[0]) == "" {
			continue
		}
		e := failedEntry{}
		if len(parts) > 1 {
			e.when, _ = time.Parse(time.RFC3339, parts[1])
		}
		if len(parts) > 2 {
			e.msg = parts[2]
		}
		entries[parts[0]] = e
	}
	return entries
}

// loadFailedList reads <dir>/.failed if it exists.
func loadFailedList(dir string) *failedList {
	f := &failedList{dir: dir, entries: map[string]failedEntry{}, before: map[string]struct{}{}}
	data, err := os.ReadFile(filepath.Join(dir, failedFileName))
	if err != nil {
		return f
	}
	for id, e := range parseFailed(data) {
		f.entries[id] = e
		f.before[id] = struct{}{}
	}
	return f
}

// failedBefore reports whether a previous run already listed the item.
func (f *failedList) failedBefore(id string) bool {
	_, ok := f.before[id]
	return ok
}

// record appends the item to the file and remembers it.
func (f *failedList) record(id string, when time.Time, itemErr error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[id] = failedEntry{when: when, msg: strings.Join(strings.Fields(itemErr.Error()), " ")}
	return recordFailedItem(f.dir, id, when, itemErr)
}

// clear forgets an item that was downloaded.
func (f *failedList) clear(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, id)
}

// rewrite replaces the file with the items that still fail, once each, oldest
// first. With none left the file is removed.
func (f *failedList) rewrite() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := filepath.Join(f.dir, failedFileName)
	if len(f.entries) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	ids := make([]string, 0, len(f.entries))
	for id := range f.entries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := f.entries[ids[i]], f.entries[ids[j]]
		if !a.when.Equal(b.when) {
			return a.when.Before(b.when)
		}
		return ids[i] < ids[j]
	})
	var b strings.Builder
	for _, id := range ids {
		b.WriteString(formatFailedLine(id, f.entries[id].when, f.entries[id].msg))
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
