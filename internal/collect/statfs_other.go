//go:build !linux

package collect

import "errors"

// tinyalloy targets Linux; elsewhere the filesystem collector needs an injected Statfs (tests do that).
func sysStatfs(string) (StatfsResult, error) { return StatfsResult{}, errors.New("statfs: linux only") }
