//go:build windows

package main

// shmBytes 在 Windows 上没有 /dev/shm，直接返回 false 让调用方跳过检查。
func shmBytes(mount string) (uint64, bool) { return 0, false }
