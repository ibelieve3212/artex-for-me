package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// 进程级临时目录缓存。首次调用时算出来并建好，之后复用。
var (
	tmpOnce sync.Once
	tmpPath string
)

// TempDir 返回 ARTEX 自己的临时目录：<BaseDir>/data/tmp。
//
// 为什么不用 os.TempDir()：
//
//	Windows 上 os.TempDir() 走 GetTempPath2W，读 TEMP/TMP/USERPROFILE 三个环境变量。
//	以服务方式启动、或用精简过的环境拉起进程时，这三个都可能是空的，此时它退化成
//	"当前盘的根目录"—— 也就是 C:\。任何 MkdirTemp("", ...) 就会在 C:\ 下建目录，
//	用户看到的就是"跑个任务 C 盘根目录多了一堆文件夹"。
//
// 落到包内 data/tmp 有三个好处：位置可预期、随包一起删、跟数据目录同盘不会跨卷。
// 目录不存在就建；建不出来（只读盘等）退回 os.TempDir()，让功能不至于直接不可用。
func TempDir() string {
	tmpOnce.Do(func() {
		d := filepath.Join(BaseDir(), "data", "tmp")
		if err := os.MkdirAll(d, 0o755); err == nil {
			tmpPath = d
			return
		}
		tmpPath = os.TempDir()
	})
	return tmpPath
}

// WarnIfSystemTempIsRoot 在系统临时目录解析到"盘根"时返回一条可读的提示，
// 供启动日志打印。这种情况说明 TEMP/TMP/USERPROFILE 都没设好，老版本会把
// 临时文件撒在 C:\ 下 —— 老用户升级后看到那条日志就知道该清什么。
//
// 返回空串表示一切正常。
func WarnIfSystemTempIsRoot() string {
	t := os.TempDir()
	if t == "" {
		return "系统临时目录为空"
	}
	vol := filepath.VolumeName(t)
	rest := strings.TrimPrefix(t, vol)
	rest = strings.Trim(rest, `\\/`)
	if rest == "" {
		return t
	}
	return ""
}

// TempDirUnder 在 data/tmp 下开一个带前缀的唯一子目录，调用方自己负责删。
//
// 等价于 os.MkdirTemp("", pattern)，只是根目录换成包内的 data/tmp。
func TempDirUnder(pattern string) (string, error) {
	return os.MkdirTemp(TempDir(), pattern)
}
