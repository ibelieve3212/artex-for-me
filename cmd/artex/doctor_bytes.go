package main

import (
	"fmt"
	"strconv"
	"strings"
)

// parsePGBytes 把 pg_settings 的 (setting, unit) 归一化成字节数。
// 单位不是固定的：work_mem 是 kB，effective_cache_size 是 8kB。
func parsePGBytes(setting, unit string) float64 {
	n, _ := strconv.ParseFloat(strings.TrimSpace(setting), 64)
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "8kb":
		return n * 8192
	case "kb":
		return n * 1024
	case "mb":
		return n * 1024 * 1024
	case "gb":
		return n * 1024 * 1024 * 1024
	case "tb":
		return n * 1024 * 1024 * 1024 * 1024
	}
	return n
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTP"[exp])
}
