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
	// starts with "login failed" because the homelab wrapper greps for it.
	ErrSignedOut = errors.New("login failed: the Google session is signed out (main frame on an account page)")

	// ErrBlocked means Google refused the session (HTTP 401/403/429, captcha,
	// "unusual traffic"). It is fatal and must not be retried.
	ErrBlocked = errors.New("blocked by Google (401/403/429 or captcha)")
)

// ClassifyLocation returns ErrSignedOut (wrapped with the host) when the main
// frame location is a Google sign-in page: accounts.google.com, the account
// chooser, or an identity verification page. Any other location returns nil.
func ClassifyLocation(location string) error {
	u, err := url.Parse(location)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	signedOut := host == "accounts.google.com" ||
		strings.HasPrefix(host, "accounts.google.") ||
		strings.Contains(path, "accountchooser") ||
		strings.Contains(path, "signinchooser") ||
		strings.Contains(path, "servicelogin") ||
		strings.Contains(path, "/signin/") ||
		strings.Contains(path, "/challenge/")
	if !signedOut {
		return nil
	}
	return fmt.Errorf("%w (at %s%s)", ErrSignedOut, host, u.Path)
}
