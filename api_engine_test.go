package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spraot/gphotos-cdp/internal/engine"
	"github.com/spraot/gphotos-cdp/internal/gperr"
	"github.com/spraot/gphotos-cdp/internal/gpweb"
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
	defer func(old func(context.Context) error) { fallbackPageCheck = old }(fallbackPageCheck)
	fallbackPageCheck = func(context.Context) error { return nil } // no browser here: a healthy tab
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

func TestFallbackNeverHappensWhenThePageIsAStopPage(t *testing.T) {
	drift := fmt.Errorf("list page 0: %w", gperr.ErrSchemaDrift)
	for name, check := range map[string]func(context.Context) error{
		"signed out": func(context.Context) error {
			return fmt.Errorf("%w (at accounts.google.com/v3/signin)", gperr.ErrSignedOut)
		},
		"blocked": func(context.Context) error { return fmt.Errorf("%w (sorry page)", gperr.ErrBlocked) },
	} {
		fallback, err := decideFallback(context.Background(), engineAuto, false, engine.Summary{}, drift, check)
		if fallback {
			t.Errorf("%s: fell back to the DOM engine", name)
		}
		if !errors.Is(err, gperr.ErrSignedOut) && !errors.Is(err, gperr.ErrBlocked) {
			t.Errorf("%s: the stop condition was lost: %v", name, err)
		}
	}
	checked := 0
	healthy := func(context.Context) error { checked++; return nil }
	if fallback, _ := decideFallback(context.Background(), engineAuto, false, engine.Summary{}, drift, healthy); !fallback || checked != 1 {
		t.Errorf("healthy page: fallback=%v checked=%d", fallback, checked)
	}
	// no fallback wanted: the page is not even looked at
	if fallback, err := decideFallback(context.Background(), engineAPI, false, engine.Summary{}, drift, healthy); fallback || err != drift || checked != 1 {
		t.Errorf("api mode: %v %v %d", fallback, err, checked)
	}
}

func TestLoginBlockedFailsAtOnceHeadlessWithoutEmail(t *testing.T) {
	for _, loc := range []string{
		"https://accounts.google.com/v3/signin/accountchooser?x=1",
		"https://accounts.google.com/v3/signin/identifier",
		"https://accounts.google.com/",
		"https://accounts.google.fr/signin",
	} {
		if err := loginBlocked(loc, true, ""); err == nil || strings.Contains(err.Error(), "login failed login failed") {
			t.Errorf("%s: %v", loc, err)
		}
		if err := loginBlocked(loc, true, "me@example.test"); err != nil {
			t.Errorf("with an email the flow may proceed: %v", err)
		}
		if err := loginBlocked(loc, false, ""); err != nil {
			t.Errorf("not headless: %v", err)
		}
	}
	for _, loc := range []string{"https://photos.google.com/", "https://www.google.com/photos/about/", "::bad"} {
		if err := loginBlocked(loc, true, ""); err != nil {
			t.Errorf("%s: %v", loc, err)
		}
	}
}

func TestLoginStepsRunAtMostOnce(t *testing.T) {
	var l loginSteps
	for _, step := range []string{"signinchooser", "accountchooser", "email", "password"} {
		if !l.can(step) || !l.once(step) {
			t.Errorf("%s: first use refused", step)
		}
		if l.can(step) || l.once(step) {
			t.Errorf("%s: second use allowed", step)
		}
	}
	if loginTimeout != 2*time.Minute {
		t.Errorf("login timeout %v", loginTimeout)
	}
}

func TestErrorFilesArePrivateAndScriptsAreStripped(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "error.png")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	for _, want := range []string{"script", "noscript", "input[type=hidden]", "outerHTML"} {
		if !strings.Contains(stripScriptsJS, want) {
			t.Errorf("the HTML dump does not handle %q", want)
		}
	}
}

func TestIsSignedOutLocationUsesTheSharedClassifier(t *testing.T) {
	for loc, want := range map[string]bool{
		"https://accounts.google.com/v3/signin/identifier": true,
		"https://www.google.com/sorry/index":               true,
		"https://www.google.com/recaptcha/api2/anchor":     true,
		"https://photos.google.com/":                       false,
	} {
		if got := isSignedOutLocation(loc); got != want {
			t.Errorf("%s: %v", loc, got)
		}
	}
}

func TestFallbackNeverHappensWhenTheTabCannotBeRead(t *testing.T) {
	drift := fmt.Errorf("list page 0: %w", gperr.ErrSchemaDrift)
	unreadable := errors.New("target closed")
	fallback, err := decideFallback(context.Background(), engineAuto, false, engine.Summary{}, drift,
		func(context.Context) error { return fmt.Errorf("the browser tab cannot be read: %w", unreadable) })
	if fallback || !errors.Is(err, unreadable) {
		t.Fatalf("fallback=%v err=%v", fallback, err)
	}
	// a dead context makes the real check fail, not pass
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := fallbackCheck(ctx); err == nil {
		t.Error("an unreadable tab must fail the fallback check")
	}
	if err := sessionCheck(ctx); err != nil {
		t.Errorf("the run-level check stays lenient: %v", err)
	}
}

func TestDiskAlmostFullUsesTheGivenLimit(t *testing.T) {
	dir := t.TempDir()
	if engine.DiskAlmostFull(dir, 1) {
		t.Error("1 byte free is always available")
	}
	if !engine.DiskAlmostFull(dir, 1<<62) {
		t.Error("a limit above any disk must report almost full")
	}
}

type fakePageChecker struct {
	check, session error
	sessions       int
}

func (f *fakePageChecker) CheckPage(context.Context) error { return f.check }
func (f *fakePageChecker) Session(context.Context) (gpweb.Session, error) {
	f.sessions++
	return gpweb.Session{}, f.session
}

func TestConfirmStop(t *testing.T) {
	ctx := context.Background()
	if err := confirmStop(ctx, &fakePageChecker{}); err != nil {
		t.Errorf("a healthy tab and session confirm nothing: %v", err)
	}
	if err := confirmStop(ctx, &fakePageChecker{check: fmt.Errorf("%w: at accounts", gpweb.ErrSignedOut)}); !errors.Is(err, gperr.ErrSignedOut) {
		t.Errorf("tab on a sign-in page: %v", err)
	}
	p := &fakePageChecker{check: &gpweb.ErrBlocked{Reason: "captcha"}}
	if err := confirmStop(ctx, p); !errors.Is(err, gperr.ErrBlocked) || p.sessions != 0 {
		t.Errorf("tab on a block page: %v (session reads %d)", err, p.sessions)
	}
	if err := confirmStop(ctx, &fakePageChecker{session: fmt.Errorf("%w: x", gpweb.ErrSignedOut)}); !errors.Is(err, gperr.ErrSignedOut) {
		t.Errorf("session read says signed out: %v", err)
	}
	if err := confirmStop(ctx, &fakePageChecker{session: errors.New("target closed")}); err != nil {
		t.Errorf("an unrelated read error is no confirmation: %v", err)
	}
}

func TestNoFallbackWhenThePageDidNotLoad(t *testing.T) {
	for loc, ok := range map[string]bool{
		"https://photos.google.com/":                     true,
		"https://photos.google.com/u/0/photos?pli=1":     true,
		"https://photos.google.com":                      true,
		"chrome-error://chromewebdata/":                  false,
		"about:blank":                                    false,
		"https://photos.google.com.example.org/":         false,
		"https://www.google.com/photos/about/?hl=fr#top": false,
	} {
		if err := pageLoaded(loc); (err == nil) != ok {
			t.Errorf("%s: %v", loc, err)
		}
	}
}
