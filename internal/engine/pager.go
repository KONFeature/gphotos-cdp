package engine

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

// zoneSlack is the widest UTC offset difference: bounds handed to the Source
// are widened by it so the engine can filter on the photo's own wall clock.
const zoneSlack = 14 * time.Hour

const (
	maxPages       = 20000
	maxEmptyPages  = 3
	maxStalePages  = 3
	minKeyLen      = 8
	maxKeyLen      = 256
	allowedKeyExpr = `^[A-Za-z0-9_-]+$`
)

var keyRe = regexp.MustCompile(allowedKeyExpr)

// validKey: the key becomes a directory name, so it must be path-safe.
func validKey(k string) bool {
	return len(k) >= minKeyLen && len(k) <= maxKeyLen && keyRe.MatchString(k)
}

// pager walks a library or album listing, validating items, dropping
// duplicates and items outside the date bounds.
type pager struct {
	src      Source
	album    string
	from, to time.Time // exact bounds on the wall-clock capture time, both inclusive (like stock); zero = open
	seen     map[string]struct{}
}

func newPager(src Source, album string, from, to time.Time) *pager {
	return &pager{src: src, album: album, from: from, to: to, seen: map[string]struct{}{}}
}

func (p *pager) inRange(it Item) bool {
	w := it.wall()
	if !p.from.IsZero() && w.Before(p.from) {
		return false
	}
	if !p.to.IsZero() && w.After(p.to) {
		return false
	}
	return true
}

// each calls fn with the new in-range items of every page until fn returns
// stop, the listing ends or the lower bound is passed. reachedEnd is true only
// when the source reported the end of the whole listing.
func (p *pager) each(ctx context.Context, fn func(items []Item) (stop bool, err error)) (reachedEnd bool, err error) {
	var wFrom, wTo time.Time
	if !p.from.IsZero() {
		wFrom = p.from.Add(-zoneSlack)
	}
	if !p.to.IsZero() {
		wTo = p.to.Add(zoneSlack)
	}
	cursor := ""
	empty, stale := 0, 0
	cursors := map[string]struct{}{}
	for page := 0; ; page++ {
		if page >= maxPages {
			return false, fmt.Errorf("%w: listing did not end after %d pages", gperr.ErrSchemaDrift, maxPages)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var items []Item
		var next string
		var raw int
		if p.album != "" {
			items, next, err = p.src.AlbumItems(ctx, p.album, cursor)
			raw = len(items)
		} else {
			items, raw, next, err = p.src.ListPage(ctx, cursor, wFrom, wTo)
		}
		if err != nil {
			return false, fmt.Errorf("list page %d: %w", page, err)
		}
		var fresh []Item
		newKeys := 0
		for _, it := range items {
			if !validKey(it.Key) {
				return false, fmt.Errorf("%w: item key %q is not an expected media key", gperr.ErrSchemaDrift, it.Key)
			}
			if _, dup := p.seen[it.Key]; dup {
				continue
			}
			p.seen[it.Key] = struct{}{}
			newKeys++
			if p.inRange(it) {
				fresh = append(fresh, it)
			}
		}
		// Empty means Google returned no row at all, before the date filter.
		if raw == 0 {
			empty++
			if next != "" && empty >= maxEmptyPages {
				return false, fmt.Errorf("%w: %d empty pages before the end of the listing", gperr.ErrSchemaDrift, empty)
			}
		} else {
			empty = 0
		}
		// A cursor cycle returns pages made of keys already seen.
		if len(items) > 0 && newKeys == 0 {
			stale++
			if stale >= maxStalePages {
				return false, fmt.Errorf("%w: %d pages in a row without a new item (cursor cycle?)", gperr.ErrSchemaDrift, stale)
			}
		} else {
			stale = 0
		}
		if len(fresh) > 0 {
			stop, err := fn(fresh)
			if err != nil {
				return false, err
			}
			if stop {
				return false, nil
			}
		}
		if next == "" {
			return true, nil
		}
		if _, again := cursors[next]; again || next == cursor {
			return false, fmt.Errorf("%w: listing cursor did not advance", gperr.ErrSchemaDrift)
		}
		cursors[next] = struct{}{}
		// Library pages are newest first: once a page reaches below the lower
		// bound, nothing further can be in range.
		if p.album == "" && !wFrom.IsZero() && len(items) > 0 && items[len(items)-1].CaptureMs < wFrom.UnixMilli() {
			return false, nil
		}
		cursor = next
	}
}
