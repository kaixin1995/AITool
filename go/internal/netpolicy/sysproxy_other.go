//go:build !windows

package netpolicy

import "net/url"

func platformSystemProxy(*url.URL) (*url.URL, error) {
	return nil, nil
}
