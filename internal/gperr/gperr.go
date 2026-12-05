// Package gperr holds the error classes shared by the api engine, its download
// manager and its Source implementations, so each side can report them without
// importing the others.
package gperr

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

var (
	// ErrSchemaDrift means Google's responses no longer have the shape the
	// Source understands (unknown layout, failed canary). The whole run should
	// fall back to the DOM engine.
	ErrSchemaDrift = errors.New("api schema drift")

	// ErrSignedOut means the session is no longer signed in. The message
	// starts with "login failed" because a wrapper script greps for it.
	ErrSignedOut = errors.New("login failed: the Google session is signed out (main frame on an account page)")

	// ErrBlocked means Google refused the session (HTTP 401/403/429, captcha,
	// "unusual traffic"). It is fatal and must not be retried.
	ErrBlocked = errors.New("blocked by Google (401/403/429 or captcha)")
)

// ClassifyPage is the one stop-page classifier of the api engine. location is
// the main frame (or a frame navigation target) URL, title the page title
// (may be empty).
//
//   - sign-in pages (accounts.google.com: sign-in, account chooser, challenge,
//     "Verify it's you") give ErrSignedOut;
//   - Google's block pages (www.google.com/sorry/, recaptcha, or a title with
//     "unusual traffic" on an accounts or sorry page) give ErrBlocked.
//
// The title is only read on accounts.google.* and google.*/sorry/ pages.
// Anything else returns nil.
func ClassifyPage(location, title string) error {
	t := strings.ToLower(title)
	u, err := url.Parse(location)
	if err != nil || location == "" {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	at := host + u.Path
	onAccounts := host == "accounts.google.com" || strings.HasPrefix(host, "accounts.google.")
	onSorry := strings.HasPrefix(host, "www.google.") && strings.HasPrefix(path, "/sorry/")
	// The title is only evidence on Google's own account and block pages: on
	// photos.google.com it is the name of an album or a photo.
	if onAccounts || onSorry {
		if strings.Contains(t, "unusual traffic") {
			return fmt.Errorf("%w (page title %q at %s)", ErrBlocked, title, at)
		}
	}
	switch {
	case strings.Contains(host, "recaptcha") || strings.Contains(path, "recaptcha"):
		return fmt.Errorf("%w (captcha at %s)", ErrBlocked, at)
	case onSorry:
		return fmt.Errorf("%w (sorry page at %s)", ErrBlocked, at)
	case onAccounts,
		strings.Contains(path, "accountchooser"),
		strings.Contains(path, "signinchooser"),
		strings.Contains(path, "servicelogin"),
		strings.Contains(path, "/signin/"),
		strings.Contains(path, "/challenge/"):
		return fmt.Errorf("%w (at %s)", ErrSignedOut, at)
	}
	return nil
}

// ClassifyLocation is ClassifyPage for a URL alone.
func ClassifyLocation(location string) error { return ClassifyPage(location, "") }
