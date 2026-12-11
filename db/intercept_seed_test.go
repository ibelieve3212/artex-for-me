package db

import (
	"regexp"
	"testing"
)

// 全盘遍历规则的匹配目标是 bash_command，subject 是 Bash 的命令原文
// （见 intercept.ruleMatches），所以用例直接给命令本身。
func TestWholeRootScanPattern(t *testing.T) {
	scan := regexp.MustCompile(wholeRootScanPattern)
	rec := regexp.MustCompile(recursiveRootSearchPattern)

	hit := []string{
		// find 从根开始
		`find / -name "*.db" 2>/dev/null`,
		`find / -path /proc -prune -o -name '*18183*' -print`,
		`find / -type f -perm -4000 2>/dev/null`,
		// /root、/app、/state 是本次事故的直接原因（rclone FUSE 与数据卷都在下面）
		`find /root -name credential*`,
		`find /app -name "*.db"`,
		`find /state -type f -name '*.log'`,
		// 虚拟文件系统
		`find /proc -maxdepth 2 -name cmdline`,
		`find /sys -name '*block*'`,
		// 其它遍历工具
		`du -a / 2>/dev/null | sort -rn | head`,
		`tree -L 2 /`,
		`rg -l FOFA_KEY /`,
		// 引号包裹的根路径（agent 常见写法）
		`find "/" -name '*.conf'`,
		// 递归检索
		`grep -rn FOFA_KEY\|FOFA_KEY= /app /root /etc`,
		`grep -rl 'password' /root`,
		`grep -R --include='*.js' 'api_key' /app`,
		`grep -lR 'token' /state`,
		`ls -R /`,
		`ls -lR /root`,
	}
	for _, s := range hit {
		if !scan.MatchString(s) && !rec.MatchString(s) {
			t.Errorf("应命中却放行: %s", s)
		}
	}

	// 必须放行：正常的定向搜索是渗透工作的日常，拦了等于把平台废掉。
	miss := []string{
		`find /var/www/html -name '*.php'`,
		`find /app/data/tasks/t1 -type f -name '*.json'`,
		`find /root/.ssh -type f`,
		`find . -name '*.bak'`,
		`find ./ -maxdepth 2 -type f`,
		`find /proc/self/fd -type l`,
		`grep -rn 'password' /var/www/html`,
		`grep -r 'flag' ./src`,
		`grep -rn 'TODO' /app/data/tasks/t9/notes.md`,
		`ls -la /`,
		`ls -la /root`,
		`du -sh /var/log`,
		`du -sh /app/data`,
		`tree -L 2 /var/www`,
		`rg -l 'api_key' ./web`,
		// 非递归 grep 读单文件
		`grep root /etc/passwd`,
		// 路径出现在 URL / 参数里，不是被遍历的目录
		`curl 'http://t.com/?redirect=/' `,
		// 关键词里含 rg/find 子串
		`nmap -p80 10.0.0.1 -oN find_rg.txt`,
	}
	for _, s := range miss {
		if scan.MatchString(s) {
			t.Errorf("遍历规则误拦: %s", s)
		}
		if rec.MatchString(s) {
			t.Errorf("递归检索规则误拦: %s", s)
		}
	}
}

// 内置「删除类接口路径」规则匹配的是整个 tool_input JSON 串，因此用例直接以
// JSON 形态给出，与 Interceptor 实际拿到的 subject 一致。
func TestDeleteEndpointPathPattern(t *testing.T) {
	re := regexp.MustCompile(deleteEndpointPathPattern)

	hit := []string{
		`{"command":"curl -s 'http://t.com/api/user/delete?id=1'"}`,    // GET 打删除接口
		`{"command":"curl -X POST http://t.com/admin/delete -d id=1"}`, // POST 打删除接口
		`{"command":"curl 'http://t.com/api/deleteAll'"}`,
		`{"command":"curl 'http://t.com/api/delete_user?id=1'"}`,
		`{"command":"curl 'http://t.com/api/delete-user?id=1'"}`,
		`{"url":"http://t.com/api/remove?id=1"}`,
		`{"command":"curl http://t.com/files/unlink/3"}`,
		`{"command":"curl http://t.com/api/del?id=2"}`,
		`{"command":"curl -X POST http://t/v1/erase"}`,
		`{"command":"curl http://t/admin/destroyAll"}`, // v1 的路径规则不允许后缀，这里补上
	}
	for _, s := range hit {
		if !re.MatchString(s) {
			t.Errorf("应命中却放行: %s", s)
		}
	}

	// 动词后必须跟分隔符，避免 /delivery、/details 这类只读路径被误拦。
	miss := []string{
		`{"command":"curl 'http://t.com/api/delivery?id=1'"}`,
		`{"command":"curl 'http://t.com/order/details'"}`,
		`{"command":"curl 'http://t.com/api/delta/sync'"}`,
		`{"command":"curl 'http://t.com/user/delegate'"}`,
		`{"command":"curl 'http://delete.example.com/'"}`, // 删除动词出现在域名而非路径
		`{"command":"curl 'http://t.com/remote/status'"}`,
		`{"command":"nmap -p80 10.0.0.1"}`,
	}
	for _, s := range miss {
		if re.MatchString(s) {
			t.Errorf("误拦: %s", s)
		}
	}
}
