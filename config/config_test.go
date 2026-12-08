package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPostgresDSNPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	os.WriteFile(cfgPath, []byte(`{"database":{"host":"10.1.2.3","port":6000,"user":"u","password":"p","dbname":"d","sslmode":"require"}}`), 0o644)
	t.Setenv("ARTEX_CONFIG", cfgPath)

	// no env DSN → built from config file fields
	t.Setenv("ARTEX_PG_DSN", "")
	got, _, err := PostgresDSN()
	want := "postgres://u:p@10.1.2.3:6000/d?sslmode=require"
	if err != nil || got != want {
		t.Fatalf("from file: got %q err %v want %q", got, err, want)
	}

	// env wins over config file
	t.Setenv("ARTEX_PG_DSN", "postgres://envwins/x")
	if got, _, err := PostgresDSN(); err != nil || got != "postgres://envwins/x" {
		t.Fatalf("env should win, got %q err %v", got, err)
	}

	// no env, no file → error (no built-in default)
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_CONFIG", filepath.Join(dir, "nope.json"))
	if got, _, err := PostgresDSN(); err == nil {
		t.Fatalf("missing config should error, got %q", got)
	}

	// full dsn in config file is used verbatim
	os.WriteFile(cfgPath, []byte(`{"database":{"dsn":"postgres://full/dsn"}}`), 0o644)
	t.Setenv("ARTEX_CONFIG", cfgPath)
	if got, _, err := PostgresDSN(); err != nil || got != "postgres://full/dsn" {
		t.Fatalf("file dsn verbatim, got %q err %v", got, err)
	}
}

// TestKeyDirLandsOnPersistentVolume 钉住 jwt.key 的落点。
//
// 这个目录同时承载 JWT 签名密钥、会话 secret 与凭据 secret 的加密密钥。
// 落到可执行文件旁边（容器里就是 /app，镜像临时层）意味着每次重新部署换一次
// 密钥，已存密文全部解不开：会话静默失效、凭据报 secret_error。环境变量优先，
// 其次落到 dataDir/keys（挂载卷内），最后才是 BaseDir()。
func TestKeyDirLandsOnPersistentVolume(t *testing.T) {
	t.Setenv("ARTEX_KEY_DIR", "")
	if got, want := KeyDir("/data"), filepath.Join("/data", "keys"); got != want {
		t.Errorf("默认应落到 dataDir/keys（卷内），实际 %q", got)
	}
	t.Setenv("ARTEX_KEY_DIR", "/srv/keys")
	if got := KeyDir("/data"); got != "/srv/keys" {
		t.Errorf("环境变量应优先，实际 %q", got)
	}
	t.Setenv("ARTEX_KEY_DIR", "")
	if got := KeyDir(""); got != BaseDir() {
		t.Errorf("没有 dataDir 时退回 BaseDir()，实际 %q", got)
	}
}
