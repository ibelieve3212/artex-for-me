//go:build !windows

package server

import "syscall"

// diskFreeBytes 返回 path 所在文件系统的可用字节数。
//
// 用 Statfs 而不是解析 df：工作区回收跑在 10 分钟一次的循环里，
// 起一个子进程去读 df 既慢，又会在磁盘本身就慢的时候跟着卡住
// （宿主机上那个 df 卡死正是这么来的）。
func diskFreeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	bsize := int64(st.Bsize)
	if bsize <= 0 {
		return 0, nil
	}
	return int64(st.Bavail) * bsize, nil
}

// diskUsage 返回 path 所在文件系统的 (可用字节, 总字节)。
// 空间清理页要用「已用百分比」，比单看剩余空间直觉得多。
func diskUsage(path string) (free, total int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := int64(st.Bsize)
	if bsize <= 0 {
		return 0, 0, nil
	}
	return int64(st.Bavail) * bsize, int64(st.Blocks) * bsize, nil
}
