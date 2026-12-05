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
