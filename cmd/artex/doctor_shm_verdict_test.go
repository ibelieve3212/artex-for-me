package main

import (
	"strings"
	"testing"
)

// shmVerdict 的判定表。
//
// 这一组测试存在的理由是这条检查曾经只能连上真 PG 才跑得到，于是
// 「PG 在别的容器时别乱报」这个分支在开发机上从未执行 —— 镜像里的 doctor
// 因此对着一篇与 PG 无关的 /dev/shm 报 WARN，让人以为磁盘/共享内存要满了。
// 纯函数化之后，同机/异机 × 够/不够 四种组合都能在本地钉死。

const (
	mb = 1024 * 1024
	gb = 1024 * mb
)

func TestShmVerdict(t *testing.T) {
	cases := []struct {
		name       string
		sbRaw      string
		unit       string
		dst        string
		dsn        string
		shmTotal   int64
		shmOK      bool
		wantStatus doctorStatus
		wantIn     []string
		wantNotIn  []string
	}{
		{
			// 这次真实踩到的场景：app 与 pg 是两个 compose 服务。
			// app 容器 /dev/shm 只有默认 64MB，PG 那边 shm_size 已经设了 512m。
			// 该报「与它无关」，不能报 WARN。
			name: "PG 在别的容器：不报 WARN", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@pg:5432/artex?sslmode=disable",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docOK,
			wantIn:     []string{"不在本机", "host=pg", "shm_size: 512m"},
			wantNotIn:  []string{"< shared_buffers"},
		},
		{
			name: "PG 在别的机器 IP：不报 WARN", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@10.1.2.3:5432/artex",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docOK, wantIn: []string{"不在本机", "host=10.1.2.3"},
		},
		{
			// 真·同机且真·不够 —— 这就是必须报 WARN 的场合，
			// 报错原文会指向磁盘，所以说明里要把「缺的是共享内存」讲清楚。
			name: "同机且不够：报 WARN", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docWarn,
			wantIn:     []string{"could not resize shared memory segment", "缺的是共享内存", "shm_size: 512m"},
		},
		{
			name: "同机且不够（localhost 写法）", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "host=localhost user=u dbname=artex",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docWarn,
		},
		{
			name: "同机且充裕：OK", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 2 * gb, shmOK: true,
			wantStatus: docOK, wantIn: []string{"≥ 需求"},
		},
		{
			name: "同机刚好等于两倍：OK（不能差一个字节就报警）", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 256 * mb, shmOK: true,
			wantStatus: docOK,
		},
		{
			name: "同机差一个字节：WARN", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 256*mb - 1, shmOK: true,
			wantStatus: docWarn,
		},
		{
			// sysv / mmap 时共享内存段不落在 /dev/shm，这条检查完全不适用。
			name: "非 posix 共享内存：跳过断言", sbRaw: "16384", unit: "8kB", dst: "sysv",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docOK, wantIn: []string{"不使用 /dev/shm"},
		},
		{
			name: "读不到 /dev/shm：SKIP", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:        "postgres://u:p@127.0.0.1:5432/artex",
			shmOK:      false,
			wantStatus: docSkip,
		},
		{
			// 单位归一化：effective_cache_size 是 8kB，work_mem 是 kB。
			// 认错单位会把 128MB 当成 128 字节，检查就永远通过。
			name: "单位 kB 的 shared_buffers 也算得对", sbRaw: "131072", unit: "kB", dst: "posix",
			dsn:      "postgres://u:p@127.0.0.1:5432/artex",
			shmTotal: 200 * mb, shmOK: true,
			wantStatus: docWarn, // 131072kB = 128MB，×2 = 256MB > 200MB
		},
		{
			// 空 DSN（unix socket）按同机处理 —— 那时 PG 一定在本地。
			name: "空 DSN 按同机", sbRaw: "16384", unit: "8kB", dst: "posix",
			dsn:      "",
			shmTotal: 64 * mb, shmOK: true,
			wantStatus: docWarn,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, note := shmVerdict(c.sbRaw, c.unit, c.dst, c.dsn, c.shmTotal, c.shmOK)
			if st != c.wantStatus {
				t.Fatalf("状态 = %s，期望 %s（说明: %s）", st, c.wantStatus, note)
			}
			for _, want := range c.wantIn {
				if !strings.Contains(note, want) {
					t.Errorf("说明里缺 %q: %s", want, note)
				}
			}
			for _, bad := range c.wantNotIn {
				if strings.Contains(note, bad) {
					t.Errorf("说明里不该出现 %q: %s", bad, note)
				}
			}
		})
	}
}

// TestShmVerdictNeverWarnsOnRemote 单独钉一条不变量：只要 PG 不在本机，
// 这个检查就绝不出 WARN，无论本进程的 /dev/shm 多小。
// 上面表里是点状覆盖，这条是性质覆盖。
func TestShmVerdictNeverWarnsOnRemote(t *testing.T) {
	remotes := []string{
		"postgres://u:p@pg:5432/artex",
		"postgres://u:p@postgres:5432/artex",
		"postgres://u:p@10.0.0.9:5432/artex",
		"postgres://u:p@db.internal:5432/artex?sslmode=require",
	}
	for _, dsn := range remotes {
		for _, shm := range []int64{0, 1, 64 * mb, 255 * mb} {
			st, note := shmVerdict("16384", "8kB", "posix", dsn, shm, true)
			if st != docOK {
				t.Errorf("dsn=%q shm=%d 得到 %s，异机不该断言: %s", dsn, shm, st, note)
			}
		}
	}
}
