//go:build windows

package main

import (
	"errors"
	"math"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// agentCommandLine is the command line of the agent process (agentProcess).
func agentCommandLine(client string) []string {
	_, args := agentProcess(client)
	return args
}

// agentProcess is the agent process (claude, codex, agy) this hook runs under:
// the nearest ancestor named like client, or a node.exe running it. Its pid is
// 0 when there is none, its command line nil when it cannot be read.
func agentProcess(client string) (int, []string) {
	pid := agentPID(client)
	if pid == 0 {
		return 0, nil
	}
	args, err := windows.DecomposeCommandLine(processCommandLine(uint32(pid))) // #nosec G115 -- a pid from a Windows snapshot
	if err != nil || len(args) == 0 {
		return pid, nil
	}
	return pid, args
}

// agentPID is the pid of the agent process (claude, codex) this hook runs
// under (findAgent); 0 when there is none.
func agentPID(client string) int {
	return int(findAgent(processes(), uint32(os.Getpid()), client, processCommandLine)) // #nosec G115 -- a Windows pid is a DWORD
}

// nearestAgent is the client (claude, codex, agy) whose process is the nearest
// agent this command runs under; "" when there is none.
func nearestAgent() string {
	return findNearest(processes(), uint32(os.Getpid()), processCommandLine) // #nosec G115 -- a Windows pid is a DWORD
}

// processes is a snapshot of the running processes, nil when there is none.
func processes() map[uint32]procEntry {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	procs := map[uint32]procEntry{}
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := strings.TrimSuffix(strings.ToLower(windows.UTF16ToString(e.ExeFile[:])), ".exe")
		procs[e.ProcessID] = procEntry{parent: e.ParentProcessID, name: name}
	}
	return procs
}

// procEntry is one process of a snapshot: its parent and its lower-case
// executable name without ".exe".
type procEntry struct {
	parent uint32
	name   string
}

// ancestors is the processes above pid in procs, the nearest first: at most 10,
// for cmd.exe or a shell between a command and its agent.
func ancestors(procs map[uint32]procEntry, pid uint32) (out []uint32) {
	for range 10 {
		p, ok := procs[pid]
		if !ok || p.parent == 0 || p.parent == pid {
			break
		}
		pid = p.parent
		out = append(out, pid)
	}
	return out
}

// findAgent is the nearest process above pid named client, or a node running
// it (cmdline says). 0 when there is none.
func findAgent(procs map[uint32]procEntry, pid uint32, client string, cmdline func(uint32) string) uint32 {
	for _, pid := range ancestors(procs, pid) {
		switch name := procs[pid].name; {
		case name == client:
			return pid
		case name == "node" && strings.Contains(strings.ToLower(cmdline(pid)), client):
			return pid
		}
	}
	return 0
}

// findNearest is the client of the nearest agent process above pid. It is a
// proof, so a node counts only when it runs the agent's own package: any
// script's path may hold an agent's name.
func findNearest(procs map[uint32]procEntry, pid uint32, cmdline func(uint32) string) string {
	for _, pid := range ancestors(procs, pid) {
		switch name := procs[pid].name; name {
		case hookClaude, hookCodex, hookAgy:
			return name
		case "node":
			switch line := strings.ToLower(cmdline(pid)); {
			case strings.Contains(line, "@anthropic-ai"):
				return hookClaude
			case strings.Contains(line, "@openai"):
				return hookCodex
			}
		}
	}
	return ""
}

// processCommandLine reads process pid's command line ("" when it cannot).
func processCommandLine(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	const size = 64 << 10
	buf := make([]byte, size)
	var n uint32
	if windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), size, &n) != nil { // #nosec G103 -- NtQueryInformationProcess fills buf
		return ""
	}
	us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])) // #nosec G103 -- buf starts with the UNICODE_STRING it wrote
	return us.String()
}

// processAlive reports whether process pid still runs.
func processAlive(pid int) bool {
	if pid <= 0 || pid > math.MaxUint32 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED) // exists, not ours to query
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return true
	}
	const stillActive = 259
	return code == stillActive
}
