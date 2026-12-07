//go:build windows

package db

// shmTotalBytes 在 Windows 上没有 /dev/shm，直接返回 false 让调用方跳过检查。
// 生产部署（Linux 容器 / 实体机）走 shm_unix.go 的实现。
func shmTotalBytes(mount string) (int64, bool) { return 0, false }
