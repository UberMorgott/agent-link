//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// agentCommandLine is the command line of the agent process (claude, codex)
// this hook runs under, read from /proc: the nearest ancestor whose command
// names client. nil when there is none or /proc is missing.
func agentCommandLine(client string) []string {
	_, args := agentProcess(client)
	return args
}

// agentPID is the pid of the agent process this hook runs under
// (agentProcess); 0 when there is none.
func agentPID(client string) int {
	pid, _ := agentProcess(client)
	return pid
}

// agentProcess finds the agent process (agentCommandLine): its pid and
// command line, or 0 and nil.
func agentProcess(client string) (int, []string) {
	pid, args, _ := ancestorOf(client)
	return pid, args
}

// nearestAgent is the client (claude, codex, agy) whose process is the nearest
// agent this command runs under; "" when there is none.
func nearestAgent() string {
	_, _, client := ancestorOf(hookClaude, hookCodex, hookAgy)
	return client
}

// ancestorOf is the nearest process this one runs under whose command names one
// of clients: its pid, its command line and that client.
func ancestorOf(clients ...string) (int, []string, string) {
	pid := os.Getppid()
	for range 10 {
		if pid <= 1 {
			return 0, nil, ""
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			return 0, nil, ""
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		for _, a := range args[:min(len(args), 2)] {
			if name := strings.TrimSuffix(filepath.Base(a), ".js"); slices.Contains(clients, name) {
				return pid, args, name
			}
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return 0, nil, ""
		}
		// pid (comm) state ppid ...: comm may hold spaces, so parse after ')'.
		i := strings.LastIndexByte(string(stat), ')')
		f := strings.Fields(string(stat[i+1:]))
		if i < 0 || len(f) < 2 {
			return 0, nil, ""
		}
		if pid, err = strconv.Atoi(f[1]); err != nil {
			return 0, nil, ""
		}
	}
	return 0, nil, ""
}

// processAlive reports whether process pid still runs; pid 1 means the
// parent is gone (the waiter was re-parented to init).
func processAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
