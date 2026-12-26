package node

import (
	"time"

	"golang.org/x/sys/windows"
)

// systemBoot is when Windows started, by the present clock.
// shortcut: a shutdown with Fast Startup keeps the count running, so only a
// restart is seen; read the boot id if that ever matters.
func systemBoot() time.Time { return time.Now().Round(0).Add(-windows.DurationSinceBoot()) }
