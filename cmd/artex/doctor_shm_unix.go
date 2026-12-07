//go:build !windows

package main

import "syscall"

// shmBytes 读挂载点总容量。用 Statfs 而不是解析 df，免得依赖外部命令。
func shmBytes(mount string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(mount, &st); err != nil {
		return 0, false
	}
	return uint64(st.Blocks) * uint64(st.Bsize), true
}
