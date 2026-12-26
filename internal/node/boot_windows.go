package node

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wtsCurrentServerHandle = 0
	wtsCurrentSession      = ^uint32(0)
	wtsSessionInfoEx       = 25
)

var procWTSQuerySessionInformationW = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// wtsInfoExLevel1W mirrors Windows WTSINFOEX_LEVEL1_W (wtsapi32.h).
type wtsInfoExLevel1W struct {
	SessionID               uint32
	SessionState            uint32
	SessionFlags            int32
	WinStationName          [33]uint16
	UserName                [21]uint16
	DomainName              [18]uint16
	_                       [2]uint16 // 8-byte alignment for LARGE_INTEGER on 32-bit too
	LogonTime               int64
	ConnectTime             int64
	DisconnectTime          int64
	LastInputTime           int64
	CurrentTime             int64
	IncomingBytes           uint32
	OutgoingBytes           uint32
	IncomingFrames          uint32
	OutgoingFrames          uint32
	IncomingCompressedBytes uint32
	OutgoingCompressedBytes uint32
}

// wtsInfoExW mirrors Windows WTSINFOEXW (wtsapi32.h).
type wtsInfoExW struct {
	Level uint32
	_     uint32 // 8-byte alignment for WTSINFOEX_LEVEL_W
	Data  wtsInfoExLevel1W
}

// systemLogonID returns a stable identifier for the current Windows logon
// session ("wts:<session_id>:<logon_filetime>"), or "" on any API failure.
func systemLogonID() string {
	if procWTSQuerySessionInformationW.Find() != nil {
		return ""
	}
	var info *wtsInfoExW
	var bytesReturned uint32
	r1, _, _ := procWTSQuerySessionInformationW.Call(
		wtsCurrentServerHandle,
		uintptr(wtsCurrentSession),
		wtsSessionInfoEx,
		uintptr(unsafe.Pointer(&info)),          //nolint:gosec // G103: Win32 WTSQuerySessionInformationW out-pointer
		uintptr(unsafe.Pointer(&bytesReturned)), //nolint:gosec // G103: Win32 WTSQuerySessionInformationW out-size
	)
	if r1 == 0 || info == nil {
		return ""
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(info))) //nolint:gosec // G103: Win32 WTSFreeMemory takes the buffer pointer as uintptr
	if uintptr(bytesReturned) < unsafe.Sizeof(*info) || info.Level != 1 || info.Data.LogonTime <= 0 {
		return ""
	}
	return fmt.Sprintf("wts:%d:%d", info.Data.SessionID, info.Data.LogonTime)
}

// systemBoot is when Windows started, by the present clock (legacy fallback for
// session records saved before logon_id existed).
func systemBoot() time.Time { return time.Now().Round(0).Add(-windows.DurationSinceBoot()) }
