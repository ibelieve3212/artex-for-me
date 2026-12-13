//go:build linux

package server

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// reapIntentDirProcesses terminates any stray background processes (e.g. `nohup ... &`,
// `setsid`, daemonized `tor`, or detached Python scripts) left running under a specific
// intent workspace directory once that intent finishes or stops.
//
// It inspects both `/proc/<pid>/cwd` and `/proc/<pid>/cmdline` so scripts invoked via
// `cd /app/data/tasks/<tid>/i<iid> && python3 scan.py` are reliably caught without
// hard-blocking `nohup` while the intent is actively running.
func reapIntentDirProcesses(intentDir string) int {
	if intentDir == "" {
		return 0
	}
	cleanDir := filepath.Clean(intentDir)
	if cleanDir == "/" || cleanDir == "." {
		return 0
	}
	prefix := cleanDir + string(os.PathSeparator)
	selfPID := os.Getpid()

	victims := findIntentDirPIDs(cleanDir, prefix, selfPID)
	if len(victims) == 0 {
		return 0
	}
	for _, pid := range victims {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	// Short grace period so clean shutdowns flush output before SIGKILL.
	time.Sleep(1500 * time.Millisecond)

	killed := 0
	for _, pid := range victims {
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		killed++
	}
	if killed > 0 {
		log.Printf("[worker-reap] 意图结束，已清理 %s 下 %d 个残留子进程", cleanDir, killed)
	}
	return killed
}

func findIntentDirPIDs(cleanDir, prefix string, selfPID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		pDir := filepath.Join("/proc", e.Name())
		rawCmd, err := os.ReadFile(filepath.Join(pDir, "cmdline"))
		if err != nil || len(rawCmd) == 0 {
			continue
		}
		cmd := strings.ReplaceAll(string(rawCmd), "\x00", " ")
		// Never touch shared Chromium broker, crashpad, or artex itself.
		if strings.Contains(cmd, "/run/browser-guard/profile") ||
			strings.Contains(cmd, "broker.sh") ||
			strings.Contains(cmd, "chrome_crashpad_handler") ||
			strings.HasPrefix(cmd, "./artex") ||
			strings.HasPrefix(cmd, "/app/artex") {
			continue
		}
		matched := strings.Contains(cmd, cleanDir)
		if !matched {
			if cwd, lerr := os.Readlink(filepath.Join(pDir, "cwd")); lerr == nil {
				cwd = filepath.Clean(cwd)
				if cwd == cleanDir || strings.HasPrefix(cwd, prefix) {
					matched = true
				}
			}
		}
		if matched {
			out = append(out, pid)
		}
	}
	return out
}
