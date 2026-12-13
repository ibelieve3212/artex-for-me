package server

import (
	"os"
	"strconv"
	"strings"
)

// containerMemoryStats reads Linux cgroup v2 or v1 memory usage and hard limit
// so container deployments (e.g. Docker mem_limit=2g on an 8g/32g host) see
// their real memory ceiling instead of only the host's physical RAM.
//
// Returns (used, limit, true) when a finite container limit is active.
func containerMemoryStats() (used, limit uint64, ok bool) {
	return readContainerMemoryFrom(
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory.current",
		"/sys/fs/cgroup/memory.stat",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
		"/sys/fs/cgroup/memory/memory.usage_in_bytes",
		"/sys/fs/cgroup/memory/memory.stat",
	)
}

func readContainerMemoryFrom(v2Max, v2Cur, v2Stat, v1Lim, v1Use, v1Stat string) (used, limit uint64, ok bool) {
	// cgroup v2
	if lim, okLim := parseCgroupUint(v2Max); okLim && isFiniteCgroupLimit(lim) {
		if cur, okCur := parseCgroupUint(v2Cur); okCur {
			// Match `docker stats` working-set semantics: exclude reclaimable
			// inactive file cache so clean page cache doesn't trigger false alarms,
			// while still accounting for active file + anon + slab memory.
			if inactive := parseCgroupStatField(v2Stat, "inactive_file"); inactive > 0 && cur > inactive {
				cur -= inactive
			}
			return cur, lim, true
		}
	}
	// cgroup v1
	if lim, okLim := parseCgroupUint(v1Lim); okLim && isFiniteCgroupLimit(lim) {
		if cur, okCur := parseCgroupUint(v1Use); okCur {
			if inactive := parseCgroupStatField(v1Stat, "total_inactive_file"); inactive > 0 && cur > inactive {
				cur -= inactive
			}
			return cur, lim, true
		}
	}
	return 0, 0, false
}

// isFiniteCgroupLimit filters out unlimited sentinels ("max" is already rejected
// by strconv.ParseUint; cgroup v1 reports ~2^63-4096 when unlimited).
func isFiniteCgroupLimit(v uint64) bool {
	const maxReasonable = 1 << 50 // 1 PiB
	return v > 0 && v < maxReasonable
}

func parseCgroupUint(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseCgroupStatField(path, key string) uint64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == key {
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return v
			}
		}
	}
	return 0
}
