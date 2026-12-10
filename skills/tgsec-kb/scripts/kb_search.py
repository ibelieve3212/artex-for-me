#!/usr/bin/env python3
"""TGSEC 知识库检索器（ARTEX 技能 tgsec-kb 的入口脚本）。

为什么有它：知识库有 2.3 万个文件，agent 靠「翻目录」找弹药既慢又容易漏。
本脚本把三件事固化成命令：

  1. --route   「用户说了什么」→ 该读哪些域/文件（消费 routing.json，标注存在性）
  2. --search  全文检索（优先 ripgrep，回退纯 Python），可按域/后缀限定、给命中片段
  3. --read    读指定文件（支持行范围），路径一律相对知识库根

用法：
  python kb_search.py --route "客户后台 SQL 注入怎么打"
  python kb_search.py --search "Comment2Shell" --domain 0day-exploits --limit 8
  python kb_search.py --read "domains/CASE-INDEX.md" --lines 1-60
  python kb_search.py --stats
  python kb_search.py --json --route "..."        # 机器可读输出

知识库根：环境变量 TGSEC_KB_ROOT，缺省取 <项目根>/kb/tgsec-qtzuu。
"""
from __future__ import annotations

import argparse
import io
import json
import os
import re
import shutil
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
SKILL_DIR = os.path.dirname(HERE)
PROJECT = os.path.dirname(os.path.dirname(SKILL_DIR))
# 知识库落在部署根的 redteam/kb-tgsec（ARTEX 的 knowledge_dir 内的子目录）。
# 原版默认是 <项目根>/kb/tgsec-qtzuu，但这里 kb/ 是 Go 包目录，不能放数据。
# 需要换位置时用环境变量 TGSEC_KB_ROOT 覆盖。
DEFAULT_KB = os.path.join(PROJECT, "redteam", "kb-tgsec")
KB = os.path.abspath(os.environ.get("TGSEC_KB_ROOT") or DEFAULT_KB)
ROUTING = os.path.join(SKILL_DIR, "routing.json")

TEXT_EXT = {
    ".md", ".txt", ".json", ".yaml", ".yml", ".py", ".sh", ".ps1", ".go", ".ts", ".js",
    ".html", ".xml", ".csv", ".conf", ".ini", ".log", ".sql", ".c", ".cpp", ".h", ".java",
}

try:  # Windows 控制台默认 GBK，中文会炸；能改就改成 UTF-8
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")  # type: ignore[attr-defined]
except Exception:
    pass


def out(obj, as_json: bool, plain: str = "") -> None:
    if as_json:
        print(json.dumps(obj, ensure_ascii=False, indent=2))
    elif plain:
        print(plain)
    else:
        print(json.dumps(obj, ensure_ascii=False, indent=2))


def load_routing() -> dict:
    if not os.path.exists(ROUTING):
        return {}
    with io.open(ROUTING, encoding="utf-8") as f:
        return json.load(f)


def resolve(rel: str) -> str:
    """把知识库相对路径解析成绝对路径（容错：允许正反斜杠混用）。"""
    rel = rel.strip().replace("\\", "/").lstrip("/")
    return os.path.join(KB, *rel.split("/"))


def exists(rel: str) -> bool:
    return os.path.exists(resolve(rel))


# 同义词扩展：路由表的写法是缩写（SQLi/XSS/BOLA…），而用户说的是中文全称。
# 不扩展的话「SQL 注入」会命中不到「SQLi」这一行，路由直接失准。
ALIASES = {
    "sql注入": ["sqli", "sql injection", "注入", "sql"],
    "跨站": ["xss", "跨站脚本"],
    "xss": ["xss", "跨站"],
    "服务端请求伪造": ["ssrf"],
    "模板注入": ["ssti"],
    "反序列化": ["反序列化", "fastjson", "shiro", "log4j", "spring"],
    "越权": ["越权", "idor", "bola", "bfla", "未授权"],
    "未授权": ["未授权", "unauth", "idor"],
    "认证": ["登录", "jwt", "oauth", "session", "认证绕过"],
    "上传": ["上传", "lfi", "路径穿越"],
    "文件包含": ["lfi", "rfi", "路径穿越"],
    "侦察": ["侦察", "子域", "端口", "指纹", "fofa", "信息收集"],
    "信息收集": ["侦察", "子域", "端口", "指纹", "fofa"],
    "支付": ["支付", "trc20", "收款", "回调", "卡密"],
    "发卡": ["发卡", "独角", "卡商"],
    "钱包": ["钱包", "vi钱包", "海外付"],
    "反逻辑": ["反逻辑", "a1", "旁门"],
    "博彩": ["博彩", "代收", "代理", "白标"],
    "apk": ["apk", "frida", "jadx", "安卓"],
    "安卓": ["apk", "frida", "jadx", "安卓"],
    "ios": ["ios", "ipa", "objection", "kaslr"],
    "逆向": ["逆向", "ida", "ghidra", "pwn", "固件", "反汇编"],
    "pwn": ["pwn", "rop", "堆", "二进制"],
    "内网": ["域", "ad", "bloodhound", "kerberos", "横向"],
    "域渗透": ["域", "ad", "bloodhound", "kerberos", "adcs"],
    "云": ["云", "k8s", "容器", "ci/cd", "aws"],
    "容器": ["容器", "k8s", "云"],
    "大模型": ["llm", "prompt", "agent", "mcp", "ai"],
    "ai": ["llm", "prompt", "agent", "ai"],
    "无线": ["无线", "wifi", "ble", "zigbee"],
    "0day": ["0day", "rce 库", "组件", "cve"],
    "组件": ["组件", "0day", "cve", "版本"],
    "报告": ["实战报告", "同类案", "案例", "evidence", "怎么写报告"],
    "案例": ["案例", "同类案", "实战报告"],
    "上传点": ["上传", "lfi"],
    "版本": ["版本", "0day", "组件", "cve", "rce 库"],
    "rce": ["rce", "0day", "组件", "rce 库"],
    "cve": ["cve", "0day", "组件", "漏洞编号"],
    "漏洞": ["漏洞", "0day", "cve", "打点"],
    "cdn": ["cdn", "真实ip", "源站", "origin"],
    "真实ip": ["真实ip", "cdn", "源站", "origin"],
    "绕waf": ["waf", "绕过"],
    "waf": ["waf", "绕过", "走私"],
}


def kw_units(keyword: str) -> list[str]:
    """把一个关键词拆成可比对的单元。

    路由表里很多关键词是「给人看的组合词」：`RCE 库`、`产品名+版本`、`SQLi、XSS`。
    整串拿去匹配用户口语永远不中，所以拆成含空格/加号/顿号/斜杠的片段一起参与匹配。
    单字片段（域、云）与两字母片段（cd、ai）噪音极大，一律丢弃。
    """
    k = keyword.lower().strip()
    units = [k] if len(k) >= 2 and not re.fullmatch(r"[a-z]{2}", k) else []
    for part in re.split(r"[\s+、/]+", k):
        if len(part) >= 2 and not re.fullmatch(r"[a-z]{2}", part):
            units.append(part)
    return [u for u in dict.fromkeys(units) if u]


def unit_hits(unit: str, term: str) -> bool:
    """ASCII 单元按词边界匹配（避免 cd 命中 download），CJK 单元按子串匹配。"""
    if re.fullmatch(r"[a-z0-9._+-]+", unit):
        return re.search(r"(?<![a-z0-9])" + re.escape(unit) + r"(?![a-z0-9])", term) is not None
    return unit in term


def expand_query(query: str) -> list[str]:
    """把用户原话扩展成一串可比对的词（原文 + 去空格 + 同义词）。"""
    q = query.lower()
    terms = [q, q.replace(" ", "")]
    for canon, alts in ALIASES.items():
        if canon in q or canon in q.replace(" ", ""):
            terms.extend(a.lower() for a in alts)
    return [t for t in dict.fromkeys(terms) if t]


def route(query: str, limit: int) -> dict:
    data = load_routing()
    routes = data.get("routes", [])
    scored = []
    terms = expand_query(query)
    for r in routes:
        score = 0
        hits = []
        for kw in r.get("keywords", []):
            units = kw_units(kw)
            # 单向包含：只认「关键词出现在用户话里」。反向包含会让 sqlsqli 这种
            # 长词把分数抢走（hunt-sqli 命中「sqli」是假阳性）。
            if any(unit_hits(u, t) for u in units for t in terms):
                score += 2 + min(len(kw), 8)
                hits.append(kw)
        if score:
            # 已有 case-lessons 的域加分：实战案例优先于纯理论
            paths = r.get("paths", [])
            if any("case-lessons" in p for p in paths):
                score += 3
            scored.append((score, hits, r))
    scored.sort(key=lambda x: -x[0])
    picks = []
    seen_paths = set()
    for score, hits, r in scored:
        sig = tuple(r.get("paths", []))
        if sig in seen_paths:  # ROUTING.md 里同一组路径会出现在多行，去掉重复上榜
            continue
        seen_paths.add(sig)
        resolved = []
        for p in r.get("paths", []):
            if "*" in p:
                # 路由表里的通配写法（domains/*/torch-hunt）：展开成实际命中的路径
                import glob as _glob
                matches = [os.path.relpath(m, KB).replace("\\", "/") for m in _glob.glob(resolve(p))][:6]
                resolved.append({"path": p, "kind": "glob", "exists": bool(matches), "sample": matches})
                continue
            hit_all = resolve(p)
            if os.path.isdir(hit_all):
                # 目录：列前几个文件，别把 2 万个文件名吐出来
                try:
                    sample = sorted(os.listdir(hit_all))[:8]
                except OSError:
                    sample = []
                resolved.append({"path": p, "kind": "dir", "exists": True, "sample": sample})
            else:
                resolved.append({"path": p, "kind": "file", "exists": os.path.exists(hit_all)})
        picks.append({"score": score, "matched_keywords": hits, "paths": resolved, "note": r.get("raw", "")})
        if len(picks) >= limit:
            break

    hard = [{"path": p, "exists": exists(p)} for p in data.get("hard_index", [])]
    return {
        "query": query,
        "kb_root": KB,
        "kb_present": os.path.isdir(KB),
        "hard_index": hard,
        "read_order": data.get("read_order", []),
        "matched": picks,
        "fallback": "未命中时读 MASTER.md 主题矩阵 + domains/CASE-INDEX.md，选最接近的域，不要猜。" if not picks else "",
    }


# ---------------- 检索 ----------------

def have_rg() -> str:
    for name in ("rg", "rg.exe"):
        p = shutil.which(name)
        if p:
            return p
    return ""


def search_rg(query: str, domain: str, exts: list[str], limit: int, context: int) -> list[dict]:
    base = resolve(domain) if domain else KB
    cmd = [have_rg(), "--line-number", "--no-heading", "--color", "never", "-i",
           "--max-columns", "240", "--max-count", "3"]
    for e in exts:
        cmd += ["-g", f"*{e}"]
    cmd += ["--", query, base]
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8",
                           errors="replace", timeout=120)
    except Exception as e:  # rg 崩了就回退
        return search_py(query, domain, exts, limit, f"rg 失败回退: {e!r}")
    hits: list[dict] = []
    for line in (p.stdout or "").splitlines():
        parts = line.split(":", 2)
        if len(parts) < 3:
            continue
        fp, ln, text = parts
        rel = os.path.relpath(fp, KB).replace("\\", "/")
        hits.append({"file": rel, "line": int(ln) if ln.isdigit() else 0, "text": text.strip()[:240]})
        if len(hits) >= limit:
            break
    return hits


def search_py(query: str, domain: str, exts: list[str], limit: int, note: str = "") -> list[dict]:
    base = resolve(domain) if domain else KB
    if not os.path.isdir(base):
        return []
    pat = re.compile(re.escape(query), re.I)
    hits: list[dict] = []
    for root, dirs, files in os.walk(base):
        dirs[:] = [d for d in dirs if d not in (".git", "node_modules", "__pycache__")]
        for fn in files:
            ext = os.path.splitext(fn)[1].lower()
            if exts and ext not in exts:
                continue
            if not exts and ext not in TEXT_EXT:
                continue
            fp = os.path.join(root, fn)
            try:
                with io.open(fp, encoding="utf-8", errors="ignore") as f:
                    for i, line in enumerate(f, 1):
                        if pat.search(line):
                            hits.append({
                                "file": os.path.relpath(fp, KB).replace("\\", "/"),
                                "line": i,
                                "text": line.strip()[:240],
                            })
                            break
            except OSError:
                continue
            if len(hits) >= limit:
                return hits
    if note and not hits:
        hits.append({"file": "", "line": 0, "text": note})
    return hits


def search(query: str, domain: str, exts: list[str], limit: int) -> dict:
    rg = have_rg()
    hits = search_rg(query, domain, exts, limit, 0) if rg else search_py(query, domain, exts, limit)
    return {
        "query": query,
        "domain": domain or "(全库)",
        "engine": "ripgrep" if rg else "python",
        "count": len(hits),
        "hits": hits,
        "hint": "命中文件用 --read <相对路径> 展开；同面 case-lessons 至少读 1 篇。" if hits else "无命中：换同义词，或用 --route 先定位域。",
    }


def stats() -> dict:
    data = load_routing()
    doms = data.get("domains", [])
    return {
        "kb_root": KB,
        "kb_present": os.path.isdir(KB),
        "files_total": sum(d["files"] for d in doms),
        "domains": doms,
        "techniques": len(data.get("techniques", [])),
        "toolkits": len(data.get("toolkits", [])),
        "sibling_skills": data.get("other_skills", []),
    }


def read_file(rel: str, lines: str) -> str:
    fp = resolve(rel)
    if not os.path.exists(fp):
        return f"文件不存在: {rel}"
    if os.path.isdir(fp):
        return f"{rel} 是目录，内容：\n" + "\n".join(sorted(os.listdir(fp))[:200])
    start, end = 1, 0
    if lines:
        m = re.match(r"^(\d+)(?:-(\d+))?$", lines.strip())
        if m:
            start = int(m.group(1))
            end = int(m.group(2)) if m.group(2) else start + 200
    with io.open(fp, encoding="utf-8", errors="replace") as f:
        body = f.readlines()
    end = end or len(body)
    chunk = body[start - 1:end]
    return f"# {rel}（第 {start}-{min(end, len(body))} 行 / 共 {len(body)} 行）\n" + "".join(chunk)


def print_human(mode: str, payload: dict) -> None:
    if mode == "route":
        print(f"知识库: {payload['kb_root']}  存在: {payload['kb_present']}")
        print("固定入口: " + " · ".join(f"{h['path']}{'' if h['exists'] else '（缺）'}" for h in payload["hard_index"]))
        if not payload["matched"]:
            print("未命中路由。" + payload["fallback"])
            return
        print("\n命中路由（按相关度）：")
        for i, m in enumerate(payload["matched"], 1):
            print(f"\n[{i}] 相关度 {m['score']}  命中词: {'、'.join(m['matched_keywords'])}")
            for p in m["paths"]:
                mark = "✓" if p["exists"] else "✗"
                extra = f"  目录，示例: {', '.join(p.get('sample', [])[:5])}" if p.get("kind") == "dir" else ""
                print(f"    {mark} {p['path']}{extra}")
        print("\n阅读顺序: " + " → ".join(payload["read_order"]))
    elif mode == "search":
        print(f"检索「{payload['query']}」 域={payload['domain']} 引擎={payload['engine']} 命中 {payload['count']}")
        for h in payload["hits"]:
            print(f"  {h['file']}:{h['line']}  {h['text']}")
        print(payload["hint"])
    elif mode == "stats":
        print(f"知识库 {payload['kb_root']} 存在={payload['kb_present']} 文件总数={payload['files_total']}")
        for d in payload["domains"][:15]:
            print(f"  {d['name']:<22} {d['files']:>6} 文件 {d['mb']:>7} MB  {d['index']}")
        print(f"手法分册 {payload['techniques']} · 脚本工具 {payload['toolkits']}")
    else:
        print(json.dumps(payload, ensure_ascii=False, indent=2))


def main() -> int:
    ap = argparse.ArgumentParser(description="TGSEC 知识库检索器")
    ap.add_argument("--route", metavar="TEXT", help="按关键词路由到该读的域/文件")
    ap.add_argument("--search", metavar="TEXT", help="全文检索")
    ap.add_argument("--read", metavar="PATH", help="读文件（知识库相对路径）")
    ap.add_argument("--lines", metavar="A-B", default="", help="配合 --read 指定行范围")
    ap.add_argument("--stats", action="store_true", help="域统计")
    ap.add_argument("--domain", default="", help="限定域目录，如 0day-exploits")
    ap.add_argument("--ext", default="", help="限定后缀，逗号分隔，如 .md,.py")
    ap.add_argument("--limit", type=int, default=12)
    ap.add_argument("--json", action="store_true", help="机器可读输出")
    args = ap.parse_args()

    if not os.path.isdir(KB) and not args.route:
        print(f"知识库不存在: {KB}（可设 TGSEC_KB_ROOT 指向别处）", file=sys.stderr)
        return 2

    exts = [e.strip() if e.strip().startswith(".") else "." + e.strip() for e in args.ext.split(",") if e.strip()]

    if args.route:
        payload = route(args.route, args.limit)
        if args.json:
            out(payload, True)
        else:
            print_human("route", payload)
        return 0
    if args.search:
        payload = search(args.search, args.domain, exts, args.limit)
        if args.json:
            out(payload, True)
        else:
            print_human("search", payload)
        return 0
    if args.read:
        text = read_file(args.read, args.lines)
        if args.json:
            out({"path": args.read, "content": text}, True)
        else:
            print(text)
        return 0
    if args.stats:
        payload = stats()
        if args.json:
            out(payload, True)
        else:
            print_human("stats", payload)
        return 0
    ap.print_help()
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
