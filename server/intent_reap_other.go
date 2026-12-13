//go:build !linux

package server

// reapIntentDirProcesses is a no-op on non-Linux hosts (/proc is Linux-only).
func reapIntentDirProcesses(_ string) int { return 0 }
