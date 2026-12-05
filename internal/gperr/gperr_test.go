package gperr

import (
	"errors"
	"strings"
	"testing"
)

func TestClassifyLocation(t *testing.T) {
	signedOut := []string{
		"https://accounts.google.com/v3/signin/identifier?continue=x",
		"https://accounts.google.com/v3/signin/accountchooser?x=1",
		"https://accounts.google.com/signin/v2/challenge/pwd",
		"https://accounts.google.com/ServiceLogin?service=photos",
		"https://accounts.google.com/signin/v2/identifier",
		"https://accounts.google.com/v3/signin/challenge/dp",
	}
	for _, loc := range signedOut {
		err := ClassifyLocation(loc)
		if !errors.Is(err, ErrSignedOut) {
			t.Errorf("%s: want ErrSignedOut, got %v", loc, err)
			continue
		}
		if !strings.HasPrefix(err.Error(), "login failed") {
			t.Errorf("%s: message must start with 'login failed': %q", loc, err)
		}
	}
	for _, loc := range []string{
		"https://photos.google.com/",
		"https://photos.google.com/photo/AF1QipTESTAAAAAAAA",
		"about:blank",
		"",
	} {
		if err := ClassifyLocation(loc); err != nil {
			t.Errorf("%s: want nil, got %v", loc, err)
		}
	}
}

func TestClassifyPage(t *testing.T) {
	signedOut := []struct{ loc, title string }{
		{"https://accounts.google.com/v3/signin/identifier", ""},
		{"https://accounts.google.com/", ""},
		{"https://accounts.google.fr/signin", ""},
		{"https://photos.google.com/x/accountchooser", ""},
		{"https://x.example/signinchooser", ""},
		{"https://x.example/signin/challenge/dp", ""},
		{"https://x.example/ServiceLogin?passive=true", ""},
		{"https://accounts.google.com/x", "Verify it's you"},
	}
	for _, c := range signedOut {
		if err := ClassifyPage(c.loc, c.title); !errors.Is(err, ErrSignedOut) {
			t.Errorf("%q %q: %v", c.loc, c.title, err)
		}
	}
	blocked := []struct{ loc, title string }{
		{"https://www.google.com/sorry/index?continue=x", ""},
		{"https://www.google.fr/sorry/index", ""},
		{"https://www.google.com/recaptcha/api2/anchor", ""},
		{"https://www.recaptcha.net/x", ""},
		{"https://accounts.google.com/x", "Our systems have detected unusual traffic"},
		{"https://www.google.com/sorry/index", "Unusual traffic from your computer network"},
	}
	for _, c := range blocked {
		if err := ClassifyPage(c.loc, c.title); !errors.Is(err, ErrBlocked) {
			t.Errorf("%q %q: %v", c.loc, c.title, err)
		}
	}
	for _, c := range []struct{ loc, title string }{
		{"https://photos.google.com/", "Google Photos"},
		// on photos.google.com the title is an album or photo name
		{"https://photos.google.com/album/AF1QipX", "Unusual traffic"},
		{"https://photos.google.com/album/AF1QipX", "Verify it was me"},
		{"https://photos.google.com/photo/AF1QipX", "Verify it's you"},
		{"https://photos.google.com/photo/AF1QipX", ""},
		{"https://www.google.com/photos/about/", "Google Photos"},
		{"", ""},
		{"about:blank", ""},
	} {
		if err := ClassifyPage(c.loc, c.title); err != nil {
			t.Errorf("%q %q classified as %v", c.loc, c.title, err)
		}
	}
}
