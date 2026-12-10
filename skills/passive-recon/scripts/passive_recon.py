#!/usr/bin/env python3
"""被动信息收集客户端 —— 全部数据源无需 API key。

模式：
  subs   <domain>  子域枚举（certspotter + crt.sh + hackertarget hostsearch）
  revip  <ip>      同 IP 反查域名（rapiddns sameip + hackertarget reversedns）
  pages  <domain>  urlscan 历史扫描（URL / IP / Server / 标题）
  wayback <domain> Wayback CDX 历史 URL
  dns    <domain>  DoH 记录（A/AAAA/NS/MX/TXT）
  ipinfo <ip>      IP 归属（国家/城市/ASN/组织）
  all    <domain>  subs + dns + pages + 前几个 IP 的 revip

输出：runs/passive-<mode>-<slug>.jsonl，每行一个对象：
  {"source","kind","host","ip","port","title","org","product","extra"}

只用标准库；单线程；每个源独立限速，429/5xx 指数退避，失败不影响其它源。
"""
import argparse
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

UA = ("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

# 每个 host 的最小请求间隔（秒）。宁慢勿封。
RATE = {
    "crt.sh": 3.0,
    "api.certspotter.com": 1.2,
    "api.hackertarget.com": 2.0,
    "rapiddns.io": 2.5,
    "urlscan.io": 1.2,
    "web.archive.org": 1.5,
    "dns.google": 0.4,
    "ip-api.com": 2.2,
}
_last_hit = {}


def _throttle(host):
    gap = RATE.get(host, 1.0)
    wait = gap - (time.time() - _last_hit.get(host, 0.0))
    if wait > 0:
        time.sleep(wait)
    _last_hit[host] = time.time()


def fetch(url, timeout=30, retries=3, headers=None):
    """返回 (status, bytes)。429/503 退避重试；其它 4xx 直接返回。"""
    host = urllib.parse.urlparse(url).hostname or ""
    hdr = {"User-Agent": UA, "Accept": "*/*"}
    if headers:
        hdr.update(headers)
    err = ""
    for attempt in range(retries):
        _throttle(host)
        try:
            req = urllib.request.Request(url, headers=hdr)
            with urllib.request.urlopen(req, timeout=timeout) as r:
                return r.status, r.read()
        except urllib.error.HTTPError as e:
            body = b""
            try:
                body = e.read()
            except Exception:
                pass
            if e.code in (429, 500, 502, 503, 504) and attempt + 1 < retries:
                wait = 2 ** attempt * 2
                print(f"[retry] {host} http={e.code}，{wait}s 后重试", file=sys.stderr)
                time.sleep(wait)
                continue
            return e.code, body
        except Exception as e:  # 超时、DNS、连接重置
            err = str(e)
            if attempt + 1 < retries:
                time.sleep(2 ** attempt)
                continue
            return 0, err.encode()
    return 0, err.encode()


def jload(body):
    try:
        return json.loads(body.decode("utf-8", "replace"))
    except Exception:
        return None


# ---------------------------------------------------------------- 各数据源

def src_certspotter(domain):
    """证书透明度，第二条链路。返回 (names set, notes)。"""
    url = ("https://api.certspotter.com/v1/issuances?domain="
           + urllib.parse.quote(domain)
           + "&include_subdomains=true&expand=dns_names")
    st, body = fetch(url)
    names = set()
    if st != 200:
        return names, f"certspotter http={st}"
    data = jload(body) or []
    for item in data:
        for n in item.get("dns_names") or []:
            h = clean_host(n, domain)
            if h:
                names.add(h)
    return names, f"certspotter {len(data)} 张证书"


def src_crtsh(domain):
    """证书透明度。crt.sh 会 429，靠 UA + 退避。"""
    url = ("https://crt.sh/?q=" + urllib.parse.quote("%." + domain)
           + "&output=json&exclude=expired")
    st, body = fetch(url, timeout=45, retries=3)
    names = set()
    if st != 200:
        return names, f"crt.sh http={st}"
    data = jload(body) or []
    for item in data:
        for n in (item.get("name_value") or "").split("\n"):
            h = clean_host(n, domain)
            if h:
                names.add(h)
    return names, f"crt.sh {len(data)} 条"


def src_hackertarget_hosts(domain):
    """hostsearch 返回 host,ip 两列。"""
    url = ("https://api.hackertarget.com/hostsearch/?q="
           + urllib.parse.quote(domain))
    st, body = fetch(url)
    pairs = []
    if st != 200:
        return pairs, f"hackertarget http={st}"
    text = body.decode("utf-8", "replace").strip()
    if "error" in text.lower() or "API count exceeded" in text:
        return pairs, f"hackertarget: {text[:60]}"
    for line in text.splitlines():
        if "," not in line:
            continue
        host, _, ip = line.partition(",")
        ip = ip.strip()
        h = clean_host(host, domain)
        if h and ip:
            pairs.append((h, ip))
    return pairs, f"hackertarget {len(pairs)} 条"


def src_rapiddns_sameip(ip):
    """同 IP 反查。返回 [(domain, ip, type)]。"""
    url = f"https://rapiddns.io/sameip/{urllib.parse.quote(ip)}?full=1"
    st, body = fetch(url, timeout=35)
    rows = []
    if st != 200:
        return rows, f"rapiddns http={st}"
    html = body.decode("utf-8", "replace")
    for tr in re.findall(r"<tr>(.*?)</tr>", html, re.S):
        cells = [re.sub(r"<[^>]+>", "", c).strip()
                 for c in re.findall(r"<td[^>]*>(.*?)</td>", tr, re.S)]
        if len(cells) >= 3 and cells[1].count(".") == 3:
            rows.append((cells[0].lower(), cells[1], cells[2]))
    return rows, f"rapiddns {len(rows)} 条"


def src_hackertarget_rev(ip):
    """反向 DNS，返回 host 列表。"""
    url = ("https://api.hackertarget.com/reversedns/?q="
           + urllib.parse.quote(ip))
    st, body = fetch(url)
    if st != 200:
        return [], f"hackertarget/rev http={st}"
    text = body.decode("utf-8", "replace").strip()
    if "No PTR" in text or "error" in text.lower():
        return [], "hackertarget/rev 无 PTR"
    hosts = []
    for line in text.splitlines():
        parts = line.split()
        if len(parts) >= 2:
            h = parts[1].strip().lower().rstrip(".")   # "192.0.32.8 www.iana.org"
        elif parts:
            h = parts[0].strip().lower().rstrip(".")
        else:
            continue
        if h and "." in h and not is_public_ip(h):
            hosts.append(h)
    return hosts, f"hackertarget/rev {len(hosts)} 条"


def src_urlscan(domain, size=100):
    url = ("https://urlscan.io/api/v1/search/?q="
           + urllib.parse.quote(f"domain:{domain}") + f"&size={size}")
    st, body = fetch(url)
    rows = []
    if st != 200:
        return rows, [], f"urlscan http={st}"
    data = jload(body) or {}
    for r in data.get("results") or []:
        p = r.get("page") or {}
        rows.append({
            "source": "urlscan", "kind": "page",
            "host": (p.get("domain") or "").lower(),
            "ip": p.get("ip") or "",
            "port": str(p.get("port") or ""),
            "title": (p.get("title") or "")[:120],
            "org": p.get("asnname") or "",
            "product": p.get("server") or "",
            "extra": p.get("url") or "",
        })
    return rows, data.get("results") or [], f"urlscan {len(rows)} 条"


def src_wayback(domain, limit=200):
    url = ("http://web.archive.org/cdx/search/cdx?url="
           + urllib.parse.quote(domain)
           + f"&output=json&limit={limit}&collapse=urlkey&fl=original,timestamp,statuscode,mimetype")
    st, body = fetch(url, timeout=45)
    rows = []
    if st != 200:
        return rows, f"wayback http={st}"
    data = jload(body) or []
    for rec in data[1:]:
        if len(rec) < 4:
            continue
        rows.append({
            "source": "wayback", "kind": "url",
            "host": domain, "ip": "", "port": "",
            "title": "", "org": "", "product": rec[3],
            "extra": f"{rec[0]} ({rec[1]}, {rec[2]})",
        })
    return rows, f"wayback {len(rows)} 条"


def doh_ips(domain):
    """只取 A/AAAA，给 all 模式兜底当 IP 种子（hackertarget 配额用完时用）。"""
    ips = []
    for rtype in ("A", "AAAA"):
        url = ("https://dns.google/resolve?name=" + urllib.parse.quote(domain)
               + f"&type={rtype}")
        st, body = fetch(url)
        if st != 200:
            continue
        d = jload(body) or {}
        for ans in d.get("Answer") or []:
            ip = str(ans.get("data", "")).strip()
            if ip and ip not in ips:
                ips.append(ip)
    return ips


def src_doh(domain):
    """Google DoH，逐个类型查。"""
    rows, notes = [], []
    for rtype in ("A", "AAAA", "NS", "MX", "TXT"):
        url = ("https://dns.google/resolve?name=" + urllib.parse.quote(domain)
               + f"&type={rtype}")
        st, body = fetch(url)
        if st != 200:
            notes.append(f"doh/{rtype} http={st}")
            continue
        d = jload(body) or {}
        for ans in d.get("Answer") or []:
            rows.append({
                "source": "doh", "kind": rtype,
                "host": domain, "ip": "",
                "port": "", "title": "",
                "org": "", "product": "",
                "extra": str(ans.get("data", ""))[:200],
            })
        notes.append(f"doh/{rtype} {len(d.get('Answer') or [])}")
    return rows, " ".join(notes)


def src_ipinfo(ip):
    url = ("http://ip-api.com/json/" + urllib.parse.quote(ip)
           + "?fields=status,country,regionName,city,isp,org,as,query")
    st, body = fetch(url)
    if st != 200:
        return [], f"ip-api http={st}"
    d = jload(body) or {}
    if d.get("status") != "success":
        return [], f"ip-api {d.get('message', 'fail')}"
    return [{
        "source": "ip-api", "kind": "ipinfo",
        "host": "", "ip": d.get("query", ip), "port": "",
        "title": d.get("city", ""), "org": d.get("org") or d.get("isp", ""),
        "product": d.get("as", ""),
        "extra": f"{d.get('country','')}/{d.get('regionName','')}",
    }], "ip-api ok"


# ---------------------------------------------------------------- 输出

# 共享 CDN 的 IP 反查没有意义：一个 IP 挂着上万个无关域名。
CDN_HINTS = ("cloudflare", "akamai", "fastly", "cloudfront", "amazon",
             "imperva", "incapsula", "sucuri", "stackpath", "bunnycdn",
             "keycdn", "azure")


def cdn_of(ip):
    """用 ip-api 的 ASN/组织名判共享 CDN，命中返回名字，否则空串。"""
    info, note = src_ipinfo(ip)
    blob = " ".join(
        f"{r.get('org','')} {r.get('product','')}" for r in info
    ).lower()
    for c in CDN_HINTS:
        if c in blob:
            return c
    return ""


def is_public_ip(ip):
    """掉私网/环回/链路本地，别拿内网地址去 rapiddns 反查。"""
    try:
        parts = [int(x) for x in ip.split(".")]
    except Exception:
        return False
    if len(parts) != 4:
        return False
    a, b = parts[0], parts[1]
    if a == 10 or a == 127 or a == 0:
        return False
    if a == 169 and b == 254:
        return False
    if a == 172 and 16 <= b <= 31:
        return False
    if a == 192 and b == 168:
        return False
    if a == 100 and 64 <= b <= 127:
        return False
    return True


HOST_OK = re.compile(r"^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$")


def clean_host(name, root=""):
    """证书里的 name_value 常混进 CN 描述和邮箱，只留合法主机名。

    "as207960 test intermediate - example.com" / "user@example.com" / "*.x.com"
    → 丢弃 / 丢弃 / x.com
    """
    n = (name or "").strip().lower()
    if not n or "@" in n or " " in n:
        return ""
    n = n.lstrip("*.").strip(".")
    if len(n) > 253 or not HOST_OK.match(n):
        return ""
    if root and n == root:
        return ""            # 根域单独记，子域列表里不要它
    if root and not n.endswith("." + root):
        return ""            # 证书可能覆盖别的域，只要目标域的
    return n


def slug(s):
    return re.sub(r"[^A-Za-z0-9._-]+", "_", s)[:60]


def write_out(rows, mode, target):
    out = f"runs/passive-{mode}-{slug(target)}.jsonl"
    os.makedirs("runs", exist_ok=True)
    seen, kept = set(), []
    for r in rows:
        k = (r.get("source"), r.get("kind"), r.get("host"),
             r.get("ip"), r.get("port"), r.get("extra", "")[:60])
        if k in seen:
            continue
        seen.add(k)
        kept.append(r)
    with open(out, "w", encoding="utf-8") as f:
        for r in kept:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    return out, len(kept)


def main():
    ap = argparse.ArgumentParser(description="免 key 被动信息收集")
    ap.add_argument("mode", choices=["subs", "revip", "pages", "wayback",
                                     "dns", "ipinfo", "all"])
    ap.add_argument("target")
    ap.add_argument("--limit", type=int, default=100,
                    help="urlscan 返回条数上限（默认 100）")
    ap.add_argument("--max-ip", type=int, default=5,
                    help="all 模式下反查 IP 的个数上限（默认 5）")
    args = ap.parse_args()

    mode, target, rows, notes = args.mode, args.target.strip(), [], []

    if mode in ("subs", "all"):
        names, n1 = src_certspotter(target)
        n2, note2 = src_crtsh(target)
        pairs, n3 = src_hackertarget_hosts(target)
        names |= n2
        notes += [n1, note2, n3]
        have = {h for h, _ in pairs}
        for h in sorted(names - have):
            rows.append({"source": "ct", "kind": "subdomain", "host": h,
                         "ip": "", "port": "", "title": "",
                         "org": "", "product": "", "extra": ""})
        for h, ip in pairs:
            rows.append({"source": "hackertarget", "kind": "subdomain",
                         "host": h, "ip": ip, "port": "", "title": "",
                         "org": "", "product": "", "extra": ""})
        if mode == "all":
            ipset = []
            for _, ip in pairs:
                if ip and is_public_ip(ip) and ip not in ipset:
                    ipset.append(ip)
            if not ipset:
                # hackertarget 配额用尽时 subs 里没有 IP，改用 DoH 解析，
                # 否则 revip 会被静默跳过（真实踩过）。
                for ip in doh_ips(target):
                    if ip and is_public_ip(ip) and ip not in ipset:
                        ipset.append(ip)
                notes.append(f"hackertarget 无 IP，改用 DoH 得到 {len(ipset)} 个")
            if not ipset:
                notes.append("没有任何公网 IP，同 IP 反查跳过")

    if mode in ("revip", "all"):
        targets = [target] if mode == "revip" else ipset[:args.max_ip]
        for ip in targets:
            cdn = cdn_of(ip)
            if cdn:
                notes.append(f"{ip} 属共享 CDN({cdn})，跳过同 IP 反查")
                rows.append({"source": "ip-api", "kind": "ipinfo",
                             "host": "", "ip": ip, "port": "",
                             "title": "", "org": cdn, "product": "",
                             "extra": "cdn-skip"})
                continue
            rset, n4 = src_rapiddns_sameip(ip)
            notes.append(f"{ip} {n4}")
            for dom, dip, rtype in rset:
                rows.append({"source": "rapiddns", "kind": "ptr",
                             "host": dom, "ip": dip, "port": "",
                             "title": "", "org": "", "product": rtype,
                             "extra": ""})
            hosts, n5 = src_hackertarget_rev(ip)
            notes.append(f"{ip} {n5}")
            for h in hosts:
                rows.append({"source": "hackertarget", "kind": "ptr",
                             "host": h, "ip": ip, "port": "", "title": "",
                             "org": "", "product": "", "extra": ""})

    if mode in ("pages", "all"):
        r, _, n6 = src_urlscan(target, args.limit)
        rows += r
        notes.append(n6)

    if mode in ("wayback",):
        r, n7 = src_wayback(target)
        rows += r
        notes.append(n7)

    if mode in ("dns", "all"):
        r, n8 = src_doh(target)
        rows += r
        notes.append(n8)

    if mode == "ipinfo":
        r, n9 = src_ipinfo(target)
        rows += r
        notes.append(n9)

    out, n = write_out(rows, mode, target)
    print("[notes] " + " | ".join(x for x in notes if x), file=sys.stderr)
    print(f"[done] {n} 行 → {out}", file=sys.stderr)

    hosts = sorted({r["host"] for r in rows if r.get("host")})
    ips = sorted({r["ip"] for r in rows if r.get("ip")})
    print(f"唯一主机名 {len(hosts)}，唯一 IP {len(ips)}")
    for h in hosts[:15]:
        print("  host", h)
    for i in ips[:10]:
        print("  ip  ", i)
    return 0


if __name__ == "__main__":
    sys.exit(main())
