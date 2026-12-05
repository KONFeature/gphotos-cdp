package engine

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// archiveName is the name Chrome announces for the zip Google builds for a motion photo.
const archiveName = "Photos.zip"

const (
	maxArchiveEntries = 16
	maxArchiveBytes   = 4 << 30 // total uncompressed size
)

var errBadArchive = errors.New("unusable zip download")

// extractArchive writes the regular files of the zip at path into dir, named by the base of
// their entry name (NFC), and sets their mtime. It returns the names, sorted. The zip is
// not trusted: entry count and sizes are bounded, only regular files are taken, names
// cannot leave dir, and the bytes written must match the declared size.
func extractArchive(path, dir string, mtime time.Time) ([]string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadArchive, err)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > maxArchiveEntries {
		return nil, fmt.Errorf("%w: %d entries", errBadArchive, len(zr.File))
	}
	var declared uint64
	for _, f := range zr.File {
		declared += f.UncompressedSize64
	}
	if declared > maxArchiveBytes {
		return nil, fmt.Errorf("%w: %d bytes declared", errBadArchive, declared)
	}
	var names []string
	used := map[string]struct{}{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: entry %q is not a regular file", errBadArchive, f.Name)
		}
		name := norm.NFC.String(filepath.Base(strings.ReplaceAll(strings.ReplaceAll(f.Name, "\\", "/"), "\x00", "")))
		if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
			return nil, fmt.Errorf("%w: entry name %q", errBadArchive, f.Name)
		}
		if _, dup := used[name]; dup {
			return nil, fmt.Errorf("%w: two entries named %q", errBadArchive, name)
		}
		used[name] = struct{}{}
		if err := extractEntry(f, filepath.Join(dir, name), mtime); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: no file in it", errBadArchive)
	}
	sort.Strings(names)
	return names, nil
}

func extractEntry(f *zip.File, dst string, mtime time.Time) error {
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("%w: %v", errBadArchive, err)
	}
	defer rc.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%w: %v", errBadArchive, err)
	}
	if uint64(n) != f.UncompressedSize64 || n == 0 {
		return fmt.Errorf("%w: entry %q has %d bytes, declared %d", errBadArchive, f.Name, n, f.UncompressedSize64)
	}
	return os.Chtimes(dst, mtime, mtime)
}

// hasStem reports whether one of names has the same name without extension as expected
// (NFC; a character Chrome could not keep may be '_'): the zip belongs to the item.
func hasStem(names []string, expected string) bool {
	stem := func(s string) []rune {
		s = norm.NFC.String(s)
		return []rune(strings.TrimSuffix(s, filepath.Ext(s)))
	}
	want := stem(expected)
	for _, n := range names {
		got := stem(n)
		if len(got) != len(want) {
			continue
		}
		ok := true
		for i := range want {
			if want[i] != got[i] && got[i] != '_' {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
