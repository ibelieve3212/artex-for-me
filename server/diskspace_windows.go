//go:build windows

package server

import "errors"

// diskFreeBytes 在 Windows 上不提供实现。
//
// 生产跑在 Linux 容器里，走 diskspace_unix.go 的 Statfs；Windows 只用于本地
// 开发和单测。返回错误而不是瞎猜一个数字——retentionWindow 把「读不到」当成
// 「按正常窗口走」，绝不会因为读不到剩余空间就突然改成激进清理。
//
// 和 cmd/artex/doctor_shm_windows.go 的处理方式一致：平台差异在这里收口，
// 调用方不需要知道自己在哪个系统上。
func diskFreeBytes(string) (int64, error) {
	return 0, errors.New("磁盘剩余空间查询在 Windows 上未实现")
}

// diskUsage 同样只在 Linux 上提供；调用方必须容忍 (0,0) 并降级显示。
func diskUsage(string) (free, total int64, err error) {
	return 0, 0, errors.New("磁盘用量查询在 Windows 上未实现")
}
