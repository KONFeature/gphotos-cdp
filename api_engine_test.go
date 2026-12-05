package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/spraot/gphotos-cdp/internal/gperr"
)

func TestAPIWorkers(t *testing.T) {
	for _, tc := range []struct {
		explicit bool
		flag     int64
		want     int
	}{
		{false, 1, 4}, // the flag default (1, for the DOM engine) does not apply
		{true, 1, 1},
		{true, 6, 6},
		{true, 8, 8},
		{true, 20, 8},
		{true, 0, 1},
	} {
		if got := apiWorkers(tc.explicit, tc.flag); got != tc.want {
			t.Errorf("apiWorkers(%v,%d) = %d, want %d", tc.explicit, tc.flag, got, tc.want)
		}
	}
}

func TestHandleAPIResultFallbackDecision(t *testing.T) {
	s := &Session{}
	if s.handleAPIResult(context.TODO(), engineAuto, nil) {
		t.Error("success must not fall back")
	}
	for name, err := range map[string]error{
		"setup failure": fmt.Errorf("%w: no source", errAPIUnavailable),
		"schema drift":  fmt.Errorf("list page 0: %w", gperr.ErrSchemaDrift),
	} {
		if !s.handleAPIResult(context.TODO(), engineAuto, err) {
			t.Errorf("%s: auto must fall back", name)
		}
	}
}
