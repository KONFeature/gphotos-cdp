//go:build !unix

package engine

import "errors"

func freeBytes(string) (uint64, error) {
	return 0, errors.New("free space is not available on this platform")
}
