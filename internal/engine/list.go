package engine

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

// ListConfig configures ListItems.
type ListConfig struct {
	Source   Source
	Album    string    // album key; empty = whole library
	From, To time.Time // as in Config
	Limit    int       // stop after this many items; negative = no limit
	Out      io.Writer
}

type itemLine struct {
	ID          string `json:"id"`
	CaptureTime string `json:"capture_time"` // RFC3339, UTC
	FileName    string `json:"file_name,omitempty"`
	Video       bool   `json:"video"`
	Favourite   bool   `json:"favourite"`
}

// ListItems prints the items as JSON lines, without downloading anything. The
// file name is printed when the item carries one (list pages do not).
func ListItems(ctx context.Context, cfg ListConfig) (int, error) {
	enc := json.NewEncoder(cfg.Out)
	n := 0
	p := newPager(cfg.Source, cfg.Album, cfg.From, cfg.To)
	_, err := p.each(ctx, func(items []Item) (bool, error) {
		for _, it := range items {
			if cfg.Limit >= 0 && n >= cfg.Limit {
				return true, nil
			}
			err := enc.Encode(itemLine{
				ID:          it.Key,
				CaptureTime: time.UnixMilli(it.CaptureMs).UTC().Format(time.RFC3339),
				FileName:    it.FileName,
				Video:       it.IsVideo,
				Favourite:   it.Favourite,
			})
			if err != nil {
				return false, err
			}
			n++
		}
		return cfg.Limit >= 0 && n >= cfg.Limit, nil
	})
	return n, err
}

type albumLine struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Count  int    `json:"count"`
	Shared bool   `json:"shared"`
}

// ListAlbums prints the albums as JSON lines.
func ListAlbums(ctx context.Context, src Source, out io.Writer) (int, error) {
	albums, err := src.Albums(ctx)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(out)
	for i, a := range albums {
		if err := enc.Encode(albumLine{Key: a.Key, Title: a.Title, Count: a.Count, Shared: a.Shared}); err != nil {
			return i, err
		}
	}
	return len(albums), nil
}
