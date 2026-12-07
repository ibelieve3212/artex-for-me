package main

import "testing"

// dsnHost 决定「本进程的 /dev/shm 是否代表 PG 的」。
// 判错的代价很具体：PG 在别的容器时误报 WARN，运维会去改 app 容器的
// shm_size（改了也没用），或者以为盘要满了。
func TestDsnHost(t *testing.T) {
	cases := []struct {
		dsn   string
		host  string
		local bool
		why   string
	}{
		{"", "", true, "空 DSN 按同机（默认 unix socket）"},
		{"postgres://u:p@localhost:5432/db", "localhost", true, "localhost"},
		{"postgres://u:p@127.0.0.1:5432/db", "127.0.0.1", true, "回环"},
		{"postgres://u:p@[::1]:5432/db", "::1", true, "IPv6 回环"},
		{"postgres://u:p@pg:5432/db", "pg", false, "compose 里的服务名 = 另一个容器"},
		{"postgres://u:p@10.0.0.5:5432/db", "10.0.0.5", false, "别的机器"},
		{"postgresql://u:p@db.internal:5432/x?sslmode=disable", "db.internal", false, "远程域名"},
		{"garbage-not-a-url", "", true, "解析失败时保守按同机"},
	}
	for _, c := range cases {
		host, local := dsnHost(c.dsn)
		if local != c.local {
			t.Errorf("%s: dsn=%q 得到 local=%v，期望 %v", c.why, c.dsn, local, c.local)
		}
		if local && c.host != "" && host != c.host {
			t.Errorf("%s: host=%q，期望 %q", c.why, host, c.host)
		}
	}
}
