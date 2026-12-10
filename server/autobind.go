package server

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// autoTool 描述一条要登记成 kind='shell' 的本地工具条目。
type autoTool struct {
	key, rel, desc string
	inTools        bool
	viaPython      bool
	// isDir 表示 rel 指向目录而不是文件。fileExistsAuto 明确排除目录，
	// 所以这类「字典目录 / 工具组根目录」必须单独用 dirExists 判定。
	isDir bool
}

// autoToolCatalog 是随包工具清单（Python 工具按解释器可用性在运行时追加）。
//
// 提到包级是为了让 agent 绑定与登记清单能被测试交叉核对：绑定名和这里对不上时
// AddAgentToToolBinding 是静默 no-op，线上表现是模型压根不知道有这个工具。
// 命名规则与部署侧清单一致：小写 + '-' 换 '_'（ligolo-agent → ligolo_agent）。
var autoToolCatalog = []autoTool{
	{"nuclei", `nuclei`, "nuclei 模板化漏洞扫描（CVE/暴露面/默认口令）", true, false, false},
	{"ffuf", `ffuf`, "目录/参数 fuzz（可替代 dirb、wfuzz）", true, false, false},
	{"naabu", `naabu`, "ProjectDiscovery 快速端口扫描", true, false, false},
	{"subfinder", `subfinder`, "子域枚举（被动源聚合）", true, false, false},
	{"dnsx", `dnsx`, "DNS 批量解析与爆破", true, false, false},
	{"chisel", `chisel`, "HTTP/WebSocket 隧道；走平台 tunnel 子系统部署，不要裸跑", true, false, false},
	{"mimikatz", `mimikatz`, "Windows 凭据提取（目标侧投递执行）", true, false, false},
	{"lazagne", `laZagne`, "本机保存口令批量提取（目标侧投递执行）", true, false, false},
	{"ligolo_agent", `ligolo-agent`, "ligolo-ng 目标侧 agent（TUN 组网）", true, false, false},
	// proxy 是控制端，在本机跑（建 TUN 网卡、给 agent 下发路由）。
	{"ligolo-proxy", `ligolo-proxy`, "ligolo-ng 控制端 proxy（本机建 TUN，接目标侧 agent）", true, false, false},
	{"peass", `peass/winPEASx64`, "提权枚举脚本集（Windows）", true, false, false},
	{"gogo", `redteam/toolkit/gogo/gogo_windows_amd64`, "gogo v2 内网自动化扫描（大网段首选）", false, false, false},
	{"fscan", `redteam/toolkit/fscan/fscan_windows_x64`, "fscan 内网综合扫描（存活/端口/未授权）", false, false, false},
	{"suo5", `suo5`, "suo5 WebShell SOCKS5 隧道（内网突破首选）", true, false, false},
	{"httpx", `httpx`, "HTTP 探测：存活、标题、指纹、技术栈，适合批量处理 URL 与子域结果", true, false, false},
	{"katana", `katana`, "Web 爬虫：抓页面链接与 JS 里暴露的接口，配合 httpx 铺面", true, false, false},
	{"gospider", `gospider`, "轻量爬虫：URL/JS 收集，内置 LinkFinder 从 JS 提链接，小内存服务器的主力", true, false, false},
	{"frpc", `frpc`, "frp 隧道客户端；走平台 tunnel 子系统部署，不要裸跑", true, false, false},
	{"frps", `frps`, "frp 隧道服务端（自有 VPS 侧）", true, false, false},
	// 目录型条目：注册的是「一组东西在哪、怎么用」，本身不可执行。
	{"impacket", `python313`, "impacket：Windows 协议工具集。secretsdump/psexec/wmiexec/smbclient/GetNPUsers/GetUserSPNs/ntlmrelayx，全部走包内 python313 绝对路径调用。", true, false, true},
	{"wordlists", `wordlists`, "常用字典目录（不可执行，供爆破类命令引用）：dir-common-10769.txt 目录/文件爆破、subdomain-20024.txt 子域枚举、top_100.txt 端口。配合 ffuf / dirsearch / ksubdomain 使用。", true, false, true},
}

// autoPyToolCatalog 是依赖 Python 解释器的工具（包内 python313 或系统 PATH 命中时登记）。
var autoPyToolCatalog = []autoTool{
	{"secretsdump", `Scripts\secretsdump.py`, "impacket：远程导出 SAM/LSA/NTDS（需域凭据或哈希）", true, true, false},
	{"psexec", `Scripts\psexec.py`, "impacket：PsExec 远程执行，拿 SYSTEM", true, true, false},
	{"wmiexec", `Scripts\wmiexec.py`, "impacket：WMI 远程执行（比 PsExec 隐蔽）", true, true, false},
	{"atexec", `Scripts\atexec.py`, "impacket：计划任务远程执行", true, true, false},
	{"smbclient", `Scripts\smbclient.py`, "impacket：SMB 文件浏览与上传下载", true, true, false},
	{"getnpusers", `Scripts\GetNPUsers.py`, "impacket：AS-REP roasting 取可爆破哈希", true, true, false},
	{"getuserspns", `Scripts\GetUserSPNs.py`, "impacket：Kerberoasting 取服务票据", true, true, false},
	{"nxc", `Scripts\_nxc-cli.py`, "NetExec：SMB/WinRM/LDAP/MSSQL 协议执行与口令喷洒", true, true, false},
	{"sqlmap", `Scripts\_sqlmap-cli.py`, "sqlmap：SQL 注入检测与利用", true, true, false},
	{"pypykatz", `Scripts\_pypykatz-cli.py`, "pypykatz：LSASS dump 离线解析", true, true, false},
	// 这两个 import 同目录模块，必须先 cd 再跑
	{"dirsearch", `dirsearch\dirsearch.py`, "目录/文件爆破（Python）。用法：先 cd 到该文件所在目录再执行", true, true, false},
	{"oneforall", `oneforall\oneforall.py`, "子域收集 OneForAll（Python）。用法：先 cd 到该文件所在目录再执行", true, true, false},
}

// autoBindLocalTools 在启动时把随包、就地可用的工具登记进 tools 表。
//
// # 为什么必须由程序自己来做
//
// 安装脚本执行时 artex 数据库和 schema 都还不存在 —— 两者都是本程序启动时
// 由 db.Open → ensureDatabase / applySchema 创建的。脚本连不上库、更绑不了表，
// 只能静默失败。放在这里则是「表刚建好、第一个请求还没进来」的时机，天然正确。
//
// # 目录约定
//
//   - 程序数据目录（dataDir）= <exeDir>/data，工具链放在它的 tools 子目录下。
//     tunnel 等子系统硬编码按这个找，所以工具必须放这里。
//   - 红队工具箱放在部署根的 redteam/toolkit（不属于运行数据，不随 dataDir 走）。
//
// 分发包结构：<root>/app/artex.exe + <root>/app/data/tools + <root>/redteam/toolkit
//
// # 幂等与不覆盖
//
// 插入语句是 ON CONFLICT (key) DO NOTHING：已有的工具不会重复插、也不会被覆盖，
// 每次启动都跑一遍只为补上新增或新放进目录的工具。
func (s *Server) autoBindLocalTools() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg

	root := deployRoot()
	exeDir := exeDirAuto()

	// 工具可能出现的目录（按优先级）：
	//   1. <dataDir>/tools          —— 程序数据目录（安装脚本/tunnel 的约定）
	//   2. <root>/data/tools        —— 整机搬迁布局
	//   3. <exeDir>/tools           —— 容器布局：Dockerfile 把 chisel/suo5 放进 /app/tools，
	//      而 /app 恰好叫 "app"，deployRoot() 会把它当成 <root>/app 退回 "/"，
	//      于是前两条都指向 /data/tools，容器里一个工具都登记不上（实测 shell 行 = 0）。
	toolDirs := []string{
		filepath.Join(s.m.dir, "tools"),
		filepath.Join(root, "data", "tools"),
		filepath.Join(exeDir, "tools"),
	}
	toolDirs = uniqueExistingDirs(toolDirs)
	// 工具箱可能出现的根（redteam/toolkit 挂在部署根下）。
	rootDirs := uniqueExistingDirs([]string{root, exeDir})
	kitDirs := make([]string, 0, len(rootDirs))
	for _, r := range rootDirs {
		kitDirs = append(kitDirs, filepath.Join(r, "redteam", "toolkit"))
	}
	kitDirs = uniqueExistingDirs(kitDirs)
	if len(toolDirs) == 0 && len(kitDirs) == 0 {
		return
	}

	pyAbs := ""
	hasPy := false
	for _, d := range toolDirs {
		p := filepath.Join(d, "python313", "python.exe")
		if fileExistsAuto(p) {
			pyAbs, hasPy = p, true
			break
		}
	}
	// 包内没带 python313 时回退系统 Python（Linux/mac 分发包就是这个情况）。
	// 以前这块整段跳过，导致买家 apt/pip 装好的 sqlmap、impacket、nxc
	// 一个都登记不上 —— agent 永远不知道有这些工具，只能用降级方案。
	sysPy := ""
	if !hasPy {
		for _, cand := range []string{"python3", "python"} {
			if p, err := exec.LookPath(cand); err == nil {
				sysPy = p
				break
			}
		}
	}

	// shell 工具不是可调用工具，只按 agent 绑定把描述追加到 Bash 的工具说明里。
	// 绑定给真正会执行命令的 agent；worker.intranet 在本仓库不存在，故不列。
	agents := `["worker","pentest","exploit","cloud","avevasion","mainagent","auto"]`

	// inTools=true 表示相对 toolsDir，否则相对部署根。
	// 拷贝一份再追加：Python 条目是按本机环境条件加入的，不能改到包级清单。
	catalog := append([]autoTool(nil), autoToolCatalog...)
	if hasPy {
		// Python 工具必须两段式调用：<python> <Scripts\xxx.py>。
		// 那些 105KB 的 .exe launcher 依赖 venv 里的解释器，换机器就废，所以不登记。
		pys := append([]autoTool(nil), autoPyToolCatalog...)
		// 这批引用的是程序数据目录下 python313 的 Scripts，需以 python313 为基准；
		// 但 dirsearch / oneforall 是独立目录（data/tools/dirsearch 等），不加前缀。
		for _, t := range pys {
			if t.key != "dirsearch" && t.key != "oneforall" {
				t.rel = `python313\` + t.rel
			}
			catalog = append(catalog, t)
		}
	} else if sysPy != "" {
		// 没有包内 python313，但系统有 python3：包内的两个 Python 脚本
		// （dirsearch / oneforall）照样能用系统解释器跑。
		pyAbs = sysPy
		for _, t := range autoPyToolCatalog {
			if t.key == "dirsearch" || t.key == "oneforall" {
				catalog = append(catalog, t)
			}
		}
	}

	// 系统 PATH 里的 Python 工具（Linux/mac 买家自行 apt/pip/pipx 安装的）。
	// 包内 python313 存在时不重复登记 —— 包内那份是配套的，优先。
	// 用 LookPath 探测命令行入口，找到哪个登记哪个，找不到静默跳过。
	if !hasPy {
		pathTools := []struct{ key, bin, desc string }{
			{"secretsdump", "secretsdump.py", "impacket：远程导出 SAM/LSA/NTDS（需域凭据或哈希）"},
			{"psexec", "psexec.py", "impacket：PsExec 远程执行，拿 SYSTEM"},
			{"wmiexec", "wmiexec.py", "impacket：WMI 远程执行（比 PsExec 隐蔽）"},
			{"atexec", "atexec.py", "impacket：计划任务远程执行"},
			{"smbclient", "smbclient.py", "impacket：SMB 文件浏览与上传下载"},
			{"getnpusers", "GetNPUsers.py", "impacket：AS-REP roasting 取可爆破哈希"},
			{"getuserspns", "GetUserSPNs.py", "impacket：Kerberoasting 取服务票据"},
			{"nxc", "nxc", "NetExec：SMB/WinRM/LDAP/MSSQL 协议执行与口令喷洒"},
			{"sqlmap", "sqlmap", "sqlmap：SQL 注入检测与利用"},
			{"pypykatz", "pypykatz", "pypykatz：LSASS dump 离线解析"},
		}
		for _, pt := range pathTools {
			if p, err := exec.LookPath(pt.bin); err == nil {
				catalog = append(catalog, autoTool{pt.key, p, pt.desc, false, false, false})
			}
		}
	}

	// 显式配置优先：容器里 chisel/suo5 走 ARTEX_*_PATH（与 tunnel 子系统同一口径），
	// 目录扫描找不到时以它为准。
	envPath := map[string]string{
		"chisel": strings.TrimSpace(os.Getenv("ARTEX_CHISEL_PATH")),
		"suo5":   strings.TrimSpace(os.Getenv("ARTEX_SUO5_PATH")),
	}

	bound := 0
	for _, t := range catalog {
		// 按优先级在候选目录里找（tools 类相对 toolsDir 们，其余相对部署根们）。
		bases := rootDirs
		if t.inTools {
			bases = toolDirs
		}
		// rel 现在不带可执行扩展名（catalog 里写 nuclei，而不是 nuclei.exe），
		// 因为 macOS/Linux 的二进制没有后缀。这里按平台补候选：
		//   Windows 先试 .exe，再试原名；其它平台先试原名，再试 .exe。
		relSlash := strings.ReplaceAll(t.rel, `\`, "/")
		// PATH 探测到的工具（exec.LookPath）给的是绝对路径，不能再拼 base，
		// 否则会变成 <root>/usr/bin/sqlmap 这种不存在的组合。
		var abs string
		if p := envPath[t.key]; p != "" && fileExistsAuto(p) {
			abs = p
		} else if strings.HasPrefix(relSlash, "/") || (len(relSlash) > 1 && relSlash[1] == ':') {
			abs = filepath.FromSlash(relSlash)
		} else {
			for _, base := range bases {
				cand := filepath.Join(base, filepath.FromSlash(relSlash))
				if hit := resolveAutoPath(cand, t.isDir); hit != "" {
					abs = hit
					break
				}
			}
			if abs == "" {
				continue
			}
		}
		if !t.isDir {
			if hit := resolveAutoPath(abs, false); hit != "" {
				abs = hit
			} else {
				continue
			}
		} else if !dirExists(abs) {
			continue
		}
		var usage string
		if t.viaPython {
			if t.key == "dirsearch" || t.key == "oneforall" {
				usage = t.desc + `  用法: cd "` + filepath.Dir(abs) + `" ; "` + pyAbs + `" "` + filepath.Base(abs) + `" <参数>`
			} else {
				usage = t.desc + `  用法: "` + pyAbs + `" "` + abs + `" <参数>`
			}
		} else if t.isDir {
			usage = t.desc + `  目录: "` + abs + `"`
		} else {
			usage = t.desc + `  用法: "` + abs + `" <参数>  (直接用绝对路径，不要用裸命令名)`
		}
		if _, err := pg.Exec(`
			INSERT INTO tools (key, system, description, schema, agents, enabled, kind, exec)
			VALUES ($1, false, $2, '{}'::jsonb, $3::jsonb, true, 'shell', '{}'::jsonb)
			ON CONFLICT (key) DO NOTHING`, t.key, usage, agents); err == nil {
			bound++
		}
	}

	if hasPy {
		// 覆盖策略：包内带了 python313 就用它 —— 只有这个解释器装了 impacket/nxc 等
		// 工具依赖的包。但要保留用户自己显式配过的路径，所以只覆盖「空的」或
		// 「指向系统 Python」的值（ARTEX 启动时会自动探测系统 Python 并写进来）。
		if _, err := pg.Exec(`
			INSERT INTO settings (key, value) VALUES ('python_interpreter', $1)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value
			WHERE COALESCE(settings.value,'') = ''
			   OR settings.value ILIKE '%PyShims%'
			   OR settings.value ILIKE '%WindowsApps%'
			   OR settings.value ILIKE '%Program Files%'`, pyAbs); err == nil {
			var cur string
			if err := pg.QueryRow(`SELECT value FROM settings WHERE key='python_interpreter'`).Scan(&cur); err == nil {
				log.Printf("[autobind] python_interpreter = %s", cur)
			}
		}
	}
	if bound > 0 {
		log.Printf("[autobind] 已登记 %d 个随包工具（部署根 %s）", bound, root)
	}
}

// resolveAutoPath 按平台补齐可执行扩展名后返回命中的路径；目录则直接判断存在性。
// 返回空串表示没找到。
func resolveAutoPath(base string, isDir bool) string {
	if isDir {
		if dirExists(base) {
			return base
		}
		return ""
	}
	var cands []string
	if runtime.GOOS == "windows" {
		cands = []string{base + ".exe", base}
	} else {
		cands = []string{base, base + ".exe"}
	}
	for _, c := range cands {
		if fileExistsAuto(c) {
			return c
		}
	}
	return ""
}

// uniqueExistingDirs 去掉空串和不存在的目录，并保序去重。
func uniqueExistingDirs(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, d := range in {
		d = strings.TrimSpace(d)
		if d == "" || seen[d] || !dirExists(d) {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// exeDirAuto 返回可执行文件所在目录（容器里就是 /app）。
func exeDirAuto() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

// deployRoot 返回部署根目录。
//
// 分发包结构是 <root>/app/artex.exe，开发/整机搬迁则是 <root>/artex.exe。
// 两种都认：目录名是 app 就上一级，否则就是 exe 所在目录。
func deployRoot() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Dir(exe)
	if strings.EqualFold(filepath.Base(dir), "app") {
		return filepath.Dir(dir)
	}
	return dir
}

func fileExistsAuto(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
