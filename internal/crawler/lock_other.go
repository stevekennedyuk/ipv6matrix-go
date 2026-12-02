//go:build !linux && !darwin

package crawler

import "fmt"

func acquireLock(path string) (func() error, error) {
	return nil, fmt.Errorf("the crawler currently supports Linux and macOS")
}
