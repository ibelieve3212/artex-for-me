package server

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLoadOrCreateJWTKeyCreatesKeyDir 覆盖「密钥目录不存在」这个真实事故：
//
//	[auth] JWT key: write jwt key: open /app/data/keys/jwt.key: no such file or directory
//
// 容器里 ARTEX_KEY_DIR 指向卷内的子目录（/app/data/keys），而这个子目录没人建。
// 修前：loadOrCreateJWTKey 直接返回错误 → 应用 exit 1 → start.sh 无限退避重启 →
// /api/health 永远不健康。修后：自己 MkdirAll 建出来。
func TestLoadOrCreateJWTKeyCreatesKeyDir(t *testing.T) {
	root := t.TempDir()
	// 刻意多套两层，确保不是「只建最后一层」侥幸通过
	keyDir := filepath.Join(root, "data", "keys")
	dataDir := filepath.Join(root, "data")

	if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
		t.Fatalf("前置条件不成立，keyDir 不该存在: %v", err)
	}

	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatalf("loadOrCreateJWTKey 返回错误: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("密钥长度 %d，期望 32", len(key))
	}

	// 落盘检查：文件存在、权限 0600、内容与返回值一致
	path := filepath.Join(keyDir, jwtKeyFilename)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("密钥文件没有落盘: %v", err)
	}
	// 权限位只在 Unix 上有意义：Windows 的 os.Stat 恒返回 0666/0777，
	// 在那边断言会假红（本地开发跑 Go 测试就走这条路）。
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("密钥文件权限 %o，期望 600", perm)
		}
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取密钥失败: %v", err)
	}
	if string(onDisk) != string(key) {
		t.Fatalf("磁盘内容与返回值不一致")
	}

	// 目录权限 0700
	if runtime.GOOS != "windows" {
		di, err := os.Stat(keyDir)
		if err != nil {
			t.Fatalf("stat keyDir: %v", err)
		}
		if perm := di.Mode().Perm(); perm != 0o700 {
			t.Fatalf("密钥目录权限 %o，期望 700", perm)
		}
	}

	// 第二次调用必须复用同一把密钥（不能每次重启换 key，否则已存会话全失效）
	again, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatalf("第二次调用失败: %v", err)
	}
	if string(again) != string(key) {
		t.Fatalf("第二次调用生成了新密钥，旧会话会全部失效")
	}
}
