#!/usr/bin/env python3
"""把 TGSEC 知识库的 ROUTING.md / MASTER.md 提炼成机器可读的 routing.json。

为什么要这一步：原仓库给的是「给人/给 AI 读的 markdown 表格」，路由靠模型肉眼比对。
吸收进工具后，路由必须能被脚本与自定义工具直接消费（关键词 → 路径 → 存在性），
否则每次都要把 7KB 表格塞进上下文再让模型自己对，既慢又会错。

输出：skills/tgsec-kb/routing.json
    routes[]   关键词组 → 必读路径（来自 ROUTING.md 两张表 + 业务作战序）
    domains[]  域清单（文件数 / 大小 / 域索引 README 路径）
    techniques[] .claude/skills/pentest-redteam/techniques/*.md 分册
    toolkits[]  .claude/skills/pentest-redteam/scripts/tools/*.py 脚本工具
    payloads[]  字典与 payload 库路径
"""
from __future__ import annotations

import io
import json
import os
import re
import sys
from datetime import datetime

HERE = os.path.dirname(os.path.abspath(__file__))          # skills/tgsec-kb/scripts
SKILL_DIR = os.path.dirname(HERE)                           # skills/tgsec-kb
PROJECT = os.path.dirname(os.path.dirname(SKILL_DIR))       # 项目根
KB = os.environ.get("TGSEC_KB_ROOT") or os.path.join(PROJECT, "kb", "tgsec-qtzuu")
OUT = os.path.join(SKILL_DIR, "routing.json")


def read(path: str) -> str:
    with io.open(path, encoding="utf-8", errors="replace") as f:
        return f.read()


def parse_route_tables(md: str) -> list[dict]:
    """解析 `| 关键词 | 路径 |` 形式的表格，返回 {keywords, paths, raw}。"""
    routes: list[dict] = []
    for line in md.splitlines():
        line = line.strip()
        if not line.startswith("|"):
            continue
        cells = [c.strip() for c in line.strip("|").split("|")]
        if len(cells) < 2:
            continue
        signal, target = cells[0], cells[1]
        if signal in ("用户话里的信号", "关键词", "客户端", "项", "主题域") or set(signal) <= set("-: "):
            continue
        if set(target) <= set("-: "):
            continue
        # 关键词列：中文顿号/斜杠/逗号分隔
        keywords = [k.strip() for k in re.split(r"[、,，/|]+", signal) if k.strip()]
        # 路径列：反引号里的相对路径
        paths = re.findall(r"`([^`]+)`", target)
        if not paths:
            continue
        # 补全「目录前缀」写法：路由表里有裸名（CASE-INDEX / windows-post / CASE-INDEX 节）
        clean_paths = []
        for p in paths:
            p = p.strip().strip("·")
            if not p or "http" in p:
                continue
            if p.endswith(" 节"):
                p = p[:-2]
            if "/" not in p and "*" not in p:
                if p.upper().startswith("CASE-INDEX"):
                    p = "domains/CASE-INDEX.md"
                elif p.endswith(".md") or p.endswith(".txt") or p.endswith(".py"):
                    p = f"domains/{p}"
                else:
                    p = f"domains/{p}/README.md"
            clean_paths.append(p)
        if not keywords or not clean_paths:
            continue
        routes.append({"keywords": keywords, "paths": clean_paths, "raw": f"{signal} → {target}"})
    return routes


# 仓库自带技能（.claude/skills/*）不在 ROUTING.md 表里，单独生成路由。
# 别名表补的是「用户口语 → 技能」这一跳，纯靠 SKILL.md 描述词会漏。
SKILL_ALIASES = {
    "cdn-origin-tracing": ["cdn", "真实ip", "源站", "绕cdn", "回源", "waf"],
    "reverse-skill": ["逆向", "apk", "frida", "脱壳", "ida", "ghidra", "pwn", "固件"],
    "pentest-execution": ["渗透纪律", "战役", "覆盖率", "反逻辑", "身份层", "活靶纪律"],
    "0day-exploit-library": ["0day", "cve", "组件洞", "rce", "版本对应"],
    "gambling-platform-pentest": ["博彩", "代收", "白标", "代理后台", "游戏平台"],
    "web-sec": ["web", "注入", "xss", "ssrf", "上传", "越权"],
    "hack-skills": ["挖洞", "src", "众测", "漏洞挖掘"],
    "black-cat-redteam": ["假设驱动", "状态机", "红队"],
    "security-kb-ingest": ["吸收", "知识入库", "沉淀"],
    "claude-bughunter": ["bugbounty", "赏金"],
    "secatlas": ["地图", "资产测绘"],
    "stopen": ["停", "收工", "结论"],
    "about-security": ["概览", "入门"],
    "tgsec-suite": ["知识库", "总路由", "攻击面"],
    "pentest-redteam": ["渗透", "红队", "打点", "手法分册", "payload", "字典"],
}


def scan_skill_routes() -> list[dict]:
    base = os.path.join(KB, ".claude", "skills")
    if not os.path.isdir(base):
        return []
    routes = []
    for name in sorted(os.listdir(base)):
        skill_md = os.path.join(base, name, "SKILL.md")
        if not os.path.isfile(skill_md):
            continue
        txt = read(skill_md)
        m = re.search(r"^description:\s*(.+)$", txt, re.M)
        desc = (m.group(1).strip().strip('"') if m else "")
        kws = [name]
        kws += [w for w in re.split(r"[-_/]", name) if len(w) >= 3]
        kws += re.findall(r"[\u4e00-\u9fff]{2,6}", desc)[:6]
        kws += SKILL_ALIASES.get(name, [])
        paths = [f".claude/skills/{name}/SKILL.md"]
        refs = os.path.join(base, name, "references")
        if os.path.isdir(refs):
            paths.append(f".claude/skills/{name}/references/")
        tools = os.path.join(base, name, "scripts", "tools")
        if os.path.isdir(tools):
            paths.append(f".claude/skills/{name}/scripts/tools/")
        routes.append({
            "keywords": [k for k in dict.fromkeys(kws) if k],
            "paths": paths,
            "raw": f"内置技能 {name}",
        })
    return routes


def scan_domains() -> list[dict]:
    root = os.path.join(KB, "domains")
    out = []
    if not os.path.isdir(root):
        return out
    for name in sorted(os.listdir(root)):
        d = os.path.join(root, name)
        if not os.path.isdir(d):
            continue
        files = 0
        size = 0
        for base, _dirs, fs in os.walk(d):
            for f in fs:
                fp = os.path.join(base, f)
                try:
                    size += os.path.getsize(fp)
                except OSError:
                    pass
                files += 1
        out.append({
            "name": name,
            "files": files,
            "mb": round(size / 1048576, 1),
            "index": f"domains/{name}/README.md" if os.path.exists(os.path.join(d, "README.md")) else "",
            "case_lessons": os.path.isdir(os.path.join(d, "case-lessons")),
        })
    out.sort(key=lambda x: -x["files"])
    return out


def scan_dir(rel: str, exts: tuple[str, ...]) -> list[str]:
    d = os.path.join(KB, rel)
    if not os.path.isdir(d):
        return []
    out = []
    for base, _dirs, fs in os.walk(d):
        for f in fs:
            if f.lower().endswith(exts):
                out.append(os.path.relpath(os.path.join(base, f), KB).replace("\\", "/"))
    return sorted(out)


def main() -> int:
    if not os.path.isdir(KB):
        print(f"知识库不存在: {KB}", file=sys.stderr)
        return 2
    routing_md = read(os.path.join(KB, "ROUTING.md"))
    master_md = read(os.path.join(KB, "MASTER.md"))

    routes = parse_route_tables(routing_md)
    routes.extend(scan_skill_routes())  # 仓库自带 15 个技能：整册入手用
    # 业务系统默认作战序（ROUTING.md §2）单独成一条硬路由
    routes.append({
        "keywords": ["业务系统", "登录", "身份层", "反逻辑", "支付", "后台"],
        "paths": [
            "domains/recon/true-false-separation-recon.md",
            "domains/auth-security/session-crypto-identity-layer.md",
            "domains/redteam-framework/anti-logic-layout.md",
            "domains/business-logic/payment-config-crown-surface.md",
            "domains/CASE-INDEX.md",
        ],
        "raw": "业务系统默认作战序（ROUTING.md §2）",
    })
    routes.append({
        "keywords": ["实战报告", "同类案", "案例", "case", "报告怎么写", "证据"],
        "paths": ["domains/CASE-INDEX.md", "domains/recon/case-lessons/README.md"],
        "raw": "案例入口（ROUTING.md §1）",
    })
    # 去重（关键词组 + 首个路径）
    seen = set()
    deduped = []
    for r in routes:
        key = (tuple(r["keywords"]), r["paths"][0])
        if key in seen:
            continue
        seen.add(key)
        deduped.append(r)

    data = {
        "generated_at": datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
        "source": "lanyz1/TGSEC-Qtzuu · ROUTING.md + MASTER.md（提炼，非原文）",
        "kb_root": "kb/tgsec-qtzuu",
        "read_order": [
            "domains/<面>/README.md",
            "case-lessons/（同面有则必读 ≥1）",
            "playbook-6000/",
            "hunter-6000/",
            "src-methods/",
        ],
        "hard_index": ["MASTER.md", "ROUTING.md", "domains/CASE-INDEX.md", "AGENTS.md"],
        "routes": deduped,
        "domains": scan_domains(),
        "techniques": scan_dir(".claude/skills/pentest-redteam/techniques", (".md",)),
        "toolkits": scan_dir(".claude/skills/pentest-redteam/scripts/tools", (".py",)),
        "payloads": [
            ".claude/skills/pentest-redteam/scripts/payloads/sql-inj.md",
            ".claude/skills/pentest-redteam/scripts/payloads/xxe.md",
            ".claude/skills/pentest-redteam/scripts/payloads/xss/",
            ".claude/skills/pentest-redteam/scripts/payloads/lfi/",
            ".claude/skills/pentest-redteam/scripts/payloads/rce/",
            ".claude/skills/pentest-redteam/scripts/payloads/ssrf/",
            ".claude/skills/pentest-redteam/scripts/payloads/reverse-shell/",
        ],
        "dictionaries": [
            ".claude/skills/pentest-redteam/scripts/dic/password-top1000.txt",
            ".claude/skills/pentest-redteam/scripts/dic/username-top10000.txt",
            ".claude/skills/pentest-redteam/scripts/dic/port/",
            ".claude/skills/pentest-redteam/scripts/dic/username/pinyin/",
        ],
        "other_skills": sorted(
            d for d in os.listdir(os.path.join(KB, ".claude", "skills"))
            if os.path.isdir(os.path.join(KB, ".claude", "skills", d))
        ) if os.path.isdir(os.path.join(KB, ".claude", "skills")) else [],
    }
    with io.open(OUT, "w", encoding="utf-8") as f:
        json.dump(data, f, ensure_ascii=False, indent=2)
    print(f"routing.json 已生成: {OUT}")
    print(f"  路由条目 {len(data['routes'])} · 域 {len(data['domains'])} · 手法分册 {len(data['techniques'])} · 脚本工具 {len(data['toolkits'])}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
