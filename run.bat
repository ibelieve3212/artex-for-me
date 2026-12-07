@echo off
chcp 936 >nul 2>&1
rem =====================================================================
rem ARTEX 本地启动（Windows）—— 连接远程 PostgreSQL
rem
rem 用法：
rem   run.bat              启动 ARTEX（前台运行，Ctrl-C 停止）
rem   run.bat rebuild      先强制重新编译 artex.exe（内嵌前端）再启动
rem   run.bat -addr :9000  其它参数原样透传给 artex
rem
rem 数据库：连 config.json 里配置的 PostgreSQL，或环境变量 ARTEX_PG_DSN。
rem 本脚本不安装、不启动、不管理任何数据库；远程库连不上时 artex 会自己报错退出。
rem
rem 启动动作交给同目录的 start.bat（它认得 artex 的退出码 75 = 页面点了
rem 「一键更新」，会重新拉起完成换装）。
rem
rem 编码说明（别改）：本文件正文是 GBK，所以第 2 行必须是 chcp 936，否则 cmd 读
rem 批处理时会把中文注释的碎片当命令执行（UTF-8 正文配 chcp 65001 已实测会错位）。
rem artex 输出的是 UTF-8，所以启动它之前切到 65001；两处切换点之后只允许出现
rem 纯 ASCII 行，中文一律留在切换之前。
rem =====================================================================

setlocal enabledelayedexpansion
cd /d "%~dp0"
set "ROOT=%~dp0"

rem =====================================================================
rem 1. 数据库配置：ARTEX_PG_DSN 优先，其次 config.json
rem =====================================================================
set "DBCFG="
if defined ARTEX_PG_DSN set "DBCFG=env"
if not defined DBCFG if exist "%ROOT%config.json" set "DBCFG=file"

if not defined DBCFG (
	echo [artex] 没有数据库配置：既没有环境变量 ARTEX_PG_DSN，也没有 config.json。 1>&2
	echo.
	echo         在项目根目录建一个 config.json，内容形如：
	echo           {
	echo             "database": {
	echo               "dsn": "postgres://用户:密码@主机:5432/artex?sslmode=require"
	echo             }
	echo           }
	echo         或设置环境变量后重试：
	echo           set ARTEX_PG_DSN=postgres://用户:密码@主机:5432/artex?sslmode=require
	exit /b 1
)
if "%DBCFG%"=="env" echo [artex] 数据库配置：环境变量 ARTEX_PG_DSN
if "%DBCFG%"=="file" echo [artex] 数据库配置：config.json

rem =====================================================================
rem 2. 编译 artex.exe（仅在缺失、或显式 rebuild 时）
rem =====================================================================
set "PASS=%*"
set "DOBUILD="
if /i "%~1"=="rebuild" (
	set "DOBUILD=1"
	set "PASS="
)
if not exist "%ROOT%artex.exe" set "DOBUILD=1"

if defined DOBUILD (
	where go >nul 2>&1
	if errorlevel 1 (
		echo [artex] 找不到 go，无法编译。装好 Go 后重试，或手动执行： 1>&2
		echo         go build -tags embedui -o artex.exe ./cmd/artex 1>&2
		exit /b 1
	)
	if exist "%ROOT%server\webui\dist\index.html" (
		echo [artex] 编译 artex.exe（内嵌前端）…
		set "CGO_ENABLED=0"
		go build -tags embedui -trimpath -ldflags "-s -w" -o artex.exe ./cmd/artex
	) else (
		echo [artex] 未找到 server\webui\dist，改为不内嵌前端编译。 1>&2
		echo         前端请另开终端：cd web ^&^& npm run dev  （访问 :5173） 1>&2
		set "CGO_ENABLED=0"
		go build -trimpath -ldflags "-s -w" -o artex.exe ./cmd/artex
	)
	if errorlevel 1 (
		echo [artex] 编译失败。 1>&2
		exit /b 1
	)
)

rem =====================================================================
rem 3. 启动（下面切 65001，之后不要出现中文）
rem =====================================================================
chcp 65001 >nul 2>&1
if exist "%ROOT%start.bat" (
	call "%ROOT%start.bat" %PASS%
) else (
	"%ROOT%artex.exe" %PASS%
)
chcp 936 >nul 2>&1

echo.
echo [artex] ARTEX 已退出。
endlocal
exit /b 0
