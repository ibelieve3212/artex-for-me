// Package config loads runtime configuration from a JSON file, with environment
// variables taking precedence. Currently it carries the PostgreSQL connection.
package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Database is the PostgreSQL connection config. Either set DSN directly, or set
// the component fields and a DSN is assembled from them.
type Database struct {
	DSN      string `json:"dsn"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	DBName   string `json:"dbname"`
	SSLMode  string `json:"sslmode"`
}

// Config is the on-disk config file shape.
type Config struct {
	Database Database `json:"database"`
	SkillDir string   `json:"skill_dir"`
	// KnowledgeDir 是跨靶标知识库目录（内含 knowledge.db + pocs/ + cve.db）。
	// 空 = 未配置，知识库与 CVE 语料功能整体停用（不是报错）：精简部署
	// 可以只跑 artex 本体不带语料。
	KnowledgeDir string `json:"knowledge_dir"`
	// TunnelPortRange 是隧道端口池（"20000-21000"）。平台侧 chisel server
	// 从这个池里挑回连口，避免和业务端口撞车；环境变量 ARTEX_TUNNEL_PORT_RANGE
	// 优先。空 = 用默认池。
	TunnelPortRange string `json:"tunnel_port_range"`
	// CallbackAddr 是目标回连平台的地址（<IP:端口> 或裸主机）。隧道部署把它写进
	// 目标侧 payload，反弹 shell 的 payload 也用它。空 = 未配置，隧道部署会明确
	// 报错而不是猜一个地址。
	CallbackAddr string `json:"callback_addr"`
	// Runtime 是运行期风控/并发开关（无休止运行、全局命令并发上限、排队上限、
	// 暴力破解拦截）。字段是指针，用来区分「没写」和「写了 false」——见
	// config/runtime.go 的 RuntimePolicy。环境变量优先，不会被这里覆盖。
	Runtime runtimeFile `json:"runtime"`
}

// KnowledgeDir 解析知识库目录，优先级：ARTEX_KB_DIR 环境变量 > config.json
// 的 knowledge_dir > ~/.dsh/redteam（DSH 桌面端的默认位置，存在才用）。
// 全都不命中返回 ""，调用方据此跳过装配。
func KnowledgeDir() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_KB_DIR")); v != "" {
		return v
	}
	if v := strings.TrimSpace(Load().KnowledgeDir); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		d := filepath.Join(home, ".dsh", "redteam")
		if _, err := os.Stat(filepath.Join(d, "knowledge.db")); err == nil {
			return d
		}
	}
	return ""
}

// BaseDir is the directory that anchors all runtime artifacts (config.json and
// the data/ store). It is the directory the running binary lives in, so a
// distributed executable keeps its files next to itself on any OS (Windows,
// Linux, …) regardless of the working directory it is launched from.
//
// When launched via `go run`, the binary is throwaway: it sits either in a temp
// build dir (cache miss → fresh link) OR straight inside the Go build cache
// (cache hit → run from $GOCACHE/.../...-d). We detect both and fall back to the
// current working directory so dev artifacts (data/, transcripts) and config
// resolve against the project dir, not the throwaway binary's location.
func BaseDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	dir := filepath.Dir(exe)
	if isGoRunDir(dir) {
		return "." // throwaway `go run` binary → use CWD
	}
	return dir
}

// isGoRunDir reports whether dir is where `go run` parked its executable: under
// the system temp dir (cache miss), or anywhere inside a Go build cache
// (…/go-build/…, the cache-hit case — NOT under os.TempDir(), which is why the
// old temp-only check failed intermittently). In both cases the binary is
// throwaway, so config/data must resolve against the CWD.
func isGoRunDir(dir string) bool {
	if tmp := os.TempDir(); tmp != "" {
		if rel, err := filepath.Rel(tmp, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	for _, seg := range strings.Split(filepath.ToSlash(dir), "/") {
		if seg == "go-build" {
			return true
		}
	}
	return false
}

// Path returns the config file path. Resolution order:
//  1. env ARTEX_CONFIG (explicit override)
//  2. ./config.json in the current working directory (running from the project
//     dir — robust no matter where `go run` placed the temp/cached binary)
//  3. config.json next to the executable (a distributed binary keeps it beside)
//
// The first existing file wins. If none exist, the CWD path is returned so the
// "not found" message points at the project dir the user most likely expected.
func Path() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_CONFIG")); v != "" {
		return v
	}
	var candidates []string
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "config.json"))
	}
	candidates = append(candidates, filepath.Join(BaseDir(), "config.json"))
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[0]
}

var loadCache struct {
	mu      sync.RWMutex
	path    string
	exists  bool
	modTime time.Time
	size    int64
	cfg     Config
}

// Load reads and parses the config file with stat-validated caching (path + mtime
// + size). A missing/unreadable file yields a zero Config (so callers fall back to
// defaults) rather than an error.
func Load() Config {
	p := Path()
	st, err := os.Stat(p)
	if err != nil {
		loadCache.mu.RLock()
		hit := loadCache.path == p && !loadCache.exists
		loadCache.mu.RUnlock()
		if hit {
			return Config{}
		}
		loadCache.mu.Lock()
		loadCache.path = p
		loadCache.exists = false
		loadCache.modTime = time.Time{}
		loadCache.size = 0
		loadCache.cfg = Config{}
		loadCache.mu.Unlock()
		return Config{}
	}
	mt := st.ModTime()
	sz := st.Size()
	loadCache.mu.RLock()
	if loadCache.path == p && loadCache.exists && loadCache.modTime.Equal(mt) && loadCache.size == sz {
		c := loadCache.cfg
		loadCache.mu.RUnlock()
		return c
	}
	loadCache.mu.RUnlock()

	var c Config
	b, readErr := os.ReadFile(p)
	if readErr != nil {
		return c
	}
	_ = json.Unmarshal(b, &c)

	loadCache.mu.Lock()
	loadCache.path = p
	loadCache.exists = true
	loadCache.modTime = mt
	loadCache.size = sz
	loadCache.cfg = c
	loadCache.mu.Unlock()
	return c
}

// KeyDir returns the directory holding jwt.key with precedence:
//
//	env ARTEX_KEY_DIR  >  dataDir/keys  >  BaseDir()
//
// 为什么需要这一层：BaseDir() 是「可执行文件所在目录」，在容器里就是 /app ——
// 那是镜像层之上的临时可写层，重新部署一次就没了。而 jwt.key 同时是 JWT 签名
// 密钥、会话 secret 的加密密钥、凭据 secret 的加密密钥，换一次等于把所有已存
// 密文变成解不开的垃圾（会话静默失效、凭据报 secret_error）。所以容器部署必须
// 把密钥放进挂载卷：设置 ARTEX_KEY_DIR=/app/data/keys。
//
// 密钥仍刻意不放在 dataDir 根下：dataDir 是文件管理器可见的工作区，密钥出现在
// 那里等于可被下载。dataDir/keys 同理不进工作区浏览路径。
func KeyDir(dataDir string) string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_KEY_DIR")); v != "" {
		return v
	}
	if strings.TrimSpace(dataDir) != "" {
		return filepath.Join(dataDir, "keys")
	}
	return BaseDir()
}

// CallbackAddr 取目标回连平台的地址，优先级：ARTEX_CALLBACK_ADDR 环境变量 >
// config.json 的 callback_addr > 空。
//
// 刻意不给默认值：猜一个地址会让目标回连到错误的地方，表现为「隧道部署成功但
// 永远连不上」——比直接报「未配置」难查得多。
func CallbackAddr() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_CALLBACK_ADDR")); v != "" {
		return v
	}
	return strings.TrimSpace(Load().CallbackAddr)
}

func TunnelPortRange() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_TUNNEL_PORT_RANGE")); v != "" {
		return v
	}
	if v := strings.TrimSpace(Load().TunnelPortRange); v != "" {
		return v
	}
	return "20000-21000"
}

// SkillDir returns the skill root directory with precedence:
//
//	env ARTEX_SKILL_DIR  >  config file (skill_dir)  >  BaseDir()/skills
//
// The directory is created if it does not exist.
func SkillDir() string {
	var d string
	if v := strings.TrimSpace(os.Getenv("ARTEX_SKILL_DIR")); v != "" {
		d = v
	} else if v := strings.TrimSpace(Load().SkillDir); v != "" {
		d = v
	} else {
		d = filepath.Join(BaseDir(), "skills")
	}
	_ = os.MkdirAll(d, 0o755)
	return d
}

// PostgresDSN resolves the connection string with precedence:
//
//	env ARTEX_PG_DSN  >  config file (database.dsn, or assembled from fields)
//
// There is NO built-in fallback: when neither source supplies a database config,
// it returns an error naming the config path it inspected, so startup fails loudly
// instead of silently connecting to a wrong default. source describes where the
// DSN came from (for startup logging).
func PostgresDSN() (dsn, source string, err error) {
	if v := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN")); v != "" {
		return v, "环境变量 ARTEX_PG_DSN", nil
	}
	db := Load().Database
	if d := strings.TrimSpace(db.DSN); d != "" {
		return d, "配置文件 " + Path() + " (database.dsn)", nil
	}
	if db.Host != "" || db.DBName != "" || db.User != "" {
		return db.buildDSN(), "配置文件 " + Path() + " (database 字段)", nil
	}
	return "", "", fmt.Errorf("未找到数据库配置：环境变量 ARTEX_PG_DSN 未设置，且配置文件 %s 未提供 database（dsn 或 host/user/dbname）。请创建该配置文件或设置环境变量后重试", Path())
}

func (d Database) buildDSN() string {
	host := d.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := d.Port
	if port == 0 {
		port = 5432
	}
	ssl := d.SSLMode
	if ssl == "" {
		ssl = "disable"
	}
	u := url.URL{
		Scheme: "postgres",
		Host:   host + ":" + strconv.Itoa(port),
		Path:   "/" + d.DBName,
	}
	if d.User != "" {
		if d.Password != "" {
			u.User = url.UserPassword(d.User, d.Password)
		} else {
			u.User = url.User(d.User)
		}
	}
	u.RawQuery = url.Values{"sslmode": {ssl}}.Encode()
	return u.String()
}

// String is a redacted view of the resolved DSN (password masked) for logging.
func Redact(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	if u.User != nil {
		if _, hasPw := u.User.Password(); hasPw {
			u.User = url.UserPassword(u.User.Username(), "****")
		}
	}
	return fmt.Sprintf("%s", u.String())
}
