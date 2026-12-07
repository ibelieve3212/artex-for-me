//go:build !windows

package db

import "syscall"

// shmTotalBytes 读挂载点总容量。用 Statfs 而不是解析 df，
// 免得依赖外部命令在镜像里存在。
func shmTotalBytes(mount string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(mount, &st); err != nil {
		return 0, false
	}
	return int64(st.Blocks) * int64(st.Bsize), true
}
