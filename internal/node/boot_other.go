//go:build !windows

package node

import "time"

// systemLogonID is unknown here: a session's own TTL ends it.
func systemLogonID() string { return "" }

// systemBoot is unknown here: a session's own TTL ends it.
func systemBoot() time.Time { return time.Time{} }
