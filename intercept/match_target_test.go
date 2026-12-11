package intercept

import (
	"regexp"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// bash_command 必须只作用于 Bash。挂在 shell_send/shell_open 上会把
// 「在目标主机上 find / -perm -4000 列 SUID」这类提权链路整条废掉——
// 内置的 chains-priv / host-enum 技能全都依赖它。
func TestBashCommandTargetScope(t *testing.T) {
	r := compiledRule{
		InterceptRule: db.InterceptRule{MatchTarget: "bash_command", MatchType: "regex", Pattern: `\bfind\s+/`},
		re:            regexp.MustCompile(`\bfind\s+/`),
	}

	yes := []struct {
		tool  string
		input string
	}{
		{"Bash", `{"command":"find / -name '*.db'"}`},
		{"Bash", `{"command":"ls -la && find /root -type f","timeout_ms":300000}`},
	}
	for _, c := range yes {
		if !ruleMatches(r, c.tool, []byte(c.input)) {
			t.Errorf("Bash 应命中: %s", c.input)
		}
	}

	no := []struct {
		why   string
		tool  string
		input string
	}{
		{"目标上的 SUID 枚举走 shell_send", "shell_send", `{"text":"find / -perm -4000 -type f 2>/dev/null"}`},
		{"交互式 shell 的启动命令", "shell_open", `{"command":"find / -xdev -perm -4000"}`},
		{"写脚本给目标用", "Write", `{"file_path":"/tmp/linpeas_light.py","content":"run('find / -perm -4000')"}`},
		{"命令本身没扫，只是描述里提到", "Bash", `{"command":"ls -la","description":"find / for dbs"}`},
	}
	for _, c := range no {
		if ruleMatches(r, c.tool, []byte(c.input)) {
			t.Errorf("%s — 不该命中: %s", c.why, c.input)
		}
	}
}
