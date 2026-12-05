package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spraot/gphotos-cdp/internal/engine"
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
	if s.handleAPIResult(context.TODO(), engineAuto, engine.Summary{}, nil) {
		t.Error("success must not fall back")
	}
	for name, err := range map[string]error{
		"setup failure": fmt.Errorf("%w: no source", errAPIUnavailable),
		"schema drift":  fmt.Errorf("list page 0: %w", gperr.ErrSchemaDrift),
	} {
		if !s.handleAPIResult(context.TODO(), engineAuto, engine.Summary{}, err) {
			t.Errorf("%s: auto must fall back", name)
		}
	}
}

func TestFallbackOnlyBeforeAnyWork(t *testing.T) {
	drift := fmt.Errorf("list page 3: %w", gperr.ErrSchemaDrift)
	unavailable := fmt.Errorf("%w: no source", errAPIUnavailable)
	for _, tc := range []struct {
		name    string
		mode    string
		listing bool
		sum     engine.Summary
		err     error
		want    bool
	}{
		{"drift before any work", engineAuto, false, engine.Summary{}, drift, true},
		{"drift after the listing", engineAuto, false, engine.Summary{ListingDone: true}, drift, false},
		{"drift after downloads", engineAuto, false, engine.Summary{Downloaded: 1}, drift, false},
		{"setup failure", engineAuto, false, engine.Summary{}, unavailable, true},
		{"api mode never falls back", engineAPI, false, engine.Summary{}, unavailable, false},
		{"list never falls back", engineAuto, true, engine.Summary{}, unavailable, false},
		{"other errors are fatal", engineAuto, false, engine.Summary{}, fmt.Errorf("boom"), false},
	} {
		if got := shouldFallBack(tc.mode, tc.listing, tc.sum, tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSignedOutMessage(t *testing.T) {
	err := fmt.Errorf("list page 0: %w (at accounts.google.com/v3/signin/identifier)", gperr.ErrSignedOut)
	msg := signedOutMessage(err)
	if !strings.HasPrefix(msg, "login failed") || strings.Count(msg, "login failed") != 1 {
		t.Errorf("message %q", msg)
	}
	if !strings.Contains(msg, "accounts.google.com") {
		t.Errorf("detail lost: %q", msg)
	}
	if got := signedOutMessage(gperr.ErrSignedOut); got != gperr.ErrSignedOut.Error() {
		t.Errorf("bare error: %q", got)
	}
}

// The api engine writes .failed lines in the DOM engine's format.
func TestFailedLineFormatMatchesDOMEngine(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", -7200))
	for _, msg := range []string{"plain", "tabs\tand\nnewlines  and   spaces", " padded "} {
		if got, want := engine.FormatFailedLine("AF1QipTEST0001", when, msg), formatFailedLine("AF1QipTEST0001", when, msg); got != want {
			t.Errorf("api %q != dom %q", got, want)
		}
	}
}
