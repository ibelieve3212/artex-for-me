# syntax=docker/dockerfile:1
#
# 运行镜像（不在镜像里编译）：只装常用工具，放入**预编译好的 Linux 单二进制**。
# 二进制由 CI 的 binaries job 交叉编译（纯 Go、无 QEMU），按目标架构放在
# 构建上下文的 dist/<TARGETARCH>/artex。这样多架构构建时 arm64 只需模拟 apt 层，
# 不再模拟 Next/Go 编译，速度快得多。
#
# 本地手动构建镜像时，先自行准备二进制：
#   cd web && npm run build:static && cd ..
#   cp -r web/out server/webui/dist
#   CGO_ENABLED=0 GOARCH=amd64 go build -tags embedui -o dist/amd64/artex ./cmd/artex
#   docker build -t artex:local .
FROM python:3.12-slim-bookworm
ARG TARGETARCH
# 常用工具：ripgrep / curl / vim，加一批 recon 常备件（按需增删）。
# Node 从 NodeSource 装 20.x：bookworm 自带的 apt nodejs 是 18，Playwright 要求 >=20。
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
    && curl -fsSL https://deb.nodesource.com/setup_20.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
# 预装 Playwright MCP 与 CLI（全局），运行时不再 npx 联网下载。
# @playwright/mcp：browser MCP 直接 `npx @playwright/mcp`（已全局装好，无需 -y/@latest）。
# @playwright/cli：提供 playwright-cli，装完顺带 --help 验证可执行。
# 再装 playwright（提供浏览器管理），装完用 --with-deps 预置 chromium 及其系统依赖，
# 同时预装同版本的 Python playwright + requests + httpx，避免运行时 agent 自行
# `pip install playwright && playwright install chromium` 拉下第二份 714MB 浏览器。
ENV PLAYWRIGHT_BROWSERS_PATH=/root/.cache/ms-playwright \
    PIP_NO_CACHE_DIR=1
RUN npm install -g @playwright/mcp@latest @playwright/cli@latest playwright@latest \
    && playwright-cli --help \
    && playwright install --with-deps chromium \
    && PW_VER=$(node -e "console.log(require('$(npm root -g)/playwright/package.json').version)" 2>/dev/null || true) \
    && { [ -n "$PW_VER" ] && pip install --no-cache-dir "playwright==${PW_VER}" requests httpx || pip install --no-cache-dir playwright requests httpx; } \
    && rm -rf /var/lib/apt/lists/*
# 运行期禁止隐式重下浏览器：共享 broker 已就绪在 127.0.0.1:9222，直接复用镜像自带的 chromium。
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
WORKDIR /app
# 预编译好的对应架构二进制（dist/amd64/artex 或 dist/arm64/artex）
COPY dist/${TARGETARCH}/artex /app/artex
# 守护启动脚本：进程退出后按退出码决定是否重新拉起，页面一键更新靠它完成换装。
# 它同时负责把 SIGTERM 转发给 artex —— docker stop 只把信号发给 PID 1，
# 不转发的话 artex 收不到、做不了优雅关闭，10 秒后被 SIGKILL 硬杀。
COPY start.sh /app/start.sh
RUN chmod +x /app/artex /app/start.sh
COPY skills/ /app/skills/
# 共享浏览器闸门（browser-guard + broker.sh）。
#
# 为什么需要：Artex 里没有任何一处代码启动浏览器 —— 浏览器是 agent 用
# playwright-cli / @playwright/mcp / python-playwright 自己拉起来的。并发下
# 每个 agent 各拉一个 Chromium（主进程 + GPU + renderer，200~700MB），4 核
# 3.9GB 的机器直接被 cgroup 打穿，现象是 exit_code=9 或
# "GPU process isn't usable."，看起来像 Artex 崩了。
#
# 落 /app/tools（非 VOLUME），由 start.sh 在看护下起唯一一个 broker，
# 所有 agent 只连不起（connect_over_cdp），各自 new_context 拿隔离。
COPY tools/browser-guard/ /app/tools/browser-guard/
RUN chmod +x /app/tools/browser-guard/browser-guard /app/tools/browser-guard/broker.sh /app/tools/browser-guard/chrome-guard
# 隧道族二进制（chisel / suo5 + suo5 目标侧 payload）：由 CI 的 binaries job 交叉
# 编译后随 dist/<arch>/tools 一起进镜像。
#
# 刻意放 /app/tools 而不是 /app/data/tools：/app/data 是 VOLUME，构建期写进去的
# 文件在运行时会被卷遮蔽（首次挂载是空的），二进制会「构建时有、跑起来没有」。
# 运行时用 ARTEX_CHISEL_PATH / ARTEX_SUO5_PATH / ARTEX_SUO5_PAYLOADS_DIR 指过来
# （见 vmtest/deploy.sh 与 README）。
COPY dist/${TARGETARCH}/tools/ /app/tools/
RUN chmod +x /app/tools/chisel /app/tools/suo5

# penelope：反弹 shell 监听器（reverse_listen 的底座）。GPL-3.0 单文件 Python，
# 按固定 commit 下载并校验 sha256 —— 不放进仓库（避免把 GPL 源码混进本仓库历史），
# 但镜像必须自带，否则 reverse_listen 只能报「penelope 未安装」。分发即分发源码：
# 该文件本身就是源码，符合 GPL 的源码可得要求。同样落 /app/tools（非 VOLUME）。
ARG PENELOPE_COMMIT=f72cd94c3793132c35cc2c87c28f0f6b8e4a6d79
ARG PENELOPE_SHA256=6973f63c366be5e2b22588468a958896eb0aebb13dcdd12392c381bc03f3f2f0
RUN curl -fsSL -o /app/tools/penelope.py        "https://raw.githubusercontent.com/brightio/penelope/${PENELOPE_COMMIT}/penelope.py"     && echo "${PENELOPE_SHA256}  /app/tools/penelope.py" | sha256sum -c -     && chmod +x /app/tools/penelope.py
# data/（SQLite + jwt.key）持久化点
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
