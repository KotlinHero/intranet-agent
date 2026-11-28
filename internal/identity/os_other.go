//go:build !windows

package identity

import "os"

func osHostname() (string, error) { return os.Hostname() }
