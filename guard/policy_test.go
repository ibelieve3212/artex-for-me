package guard

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestLaneRespectsMax 验证全局并发上限真的限住了：20 个 goroutine 抢 3 个槽，
// 任何时刻在跑的数量都不能超过 3。
func TestLaneRespectsMax(t *testing.T) {
	p := NewPolicy(3, 0, false)
	var peak int32
	var inRun int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Acquire(context.Background()); err != nil {
				t.Errorf("Acquire 失败: %v", err)
				return
			}
			n := atomic.AddInt32(&inRun, 1)
			for {
				old := atomic.LoadInt32(&peak)
				if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&inRun, -1)
			p.Release()
		}()
	}
	wg.Wait()
	if peak > 3 {
		t.Fatalf("并发峰值 %d 超过上限 3", peak)
	}
	st := p.Stats()
	if st.InUse != 0 {
		t.Fatalf("结束后仍有 %d 个槽未释放", st.InUse)
	}
	if st.Acquired != 20 {
		t.Fatalf("累计获取 %d，期望 20", st.Acquired)
	}
}

// TestLaneUnlimited 验证 max=0 时不限制（直接放行，不排队）。
func TestLaneUnlimited(t *testing.T) {
	p := NewPolicy(0, 0, false)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			_ = p.Acquire(context.Background())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("max=0 时仍在排队，应该直接放行")
	}
	if st := p.Stats(); st.Queued != 0 {
		t.Fatalf("不限流时不该产生排队，实际 %d", st.Queued)
	}
}

// TestLaneQueueFull 验证排队上限：1 个槽 + 排队上限 1，第三个请求必须被拒。
func TestLaneQueueFull(t *testing.T) {
	p := NewPolicy(1, 1, false)
	if err := p.Acquire(context.Background()); err != nil {
		t.Fatalf("第一个应该拿到: %v", err)
	}
	// 第二个进入排队（会阻塞），第三个应当立刻拿到 ErrQueueFull。
	go func() {
		time.Sleep(20 * time.Millisecond)
		p.Release()
	}()
	queued := make(chan error, 1)
	go func() { queued <- p.Acquire(context.Background()) }()
	time.Sleep(5 * time.Millisecond) // 让第二个先进排队

	if err := p.Acquire(context.Background()); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("期望 ErrQueueFull，实际 %v", err)
	}
	if err := <-queued; err != nil {
		t.Fatalf("排队的那个最终应该拿到槽: %v", err)
	}
	p.Release()
	p.Release()
}

// TestLaneReleaseOnContextCancel 验证 ctx 取消时排队的请求会退出，不占位。
func TestLaneReleaseOnContextCancel(t *testing.T) {
	p := NewPolicy(1, 0, false)
	_ = p.Acquire(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := p.Acquire(ctx); err == nil {
		t.Fatal("ctx 超时后不该拿到槽")
	}
	st := p.Stats()
	if st.Waiting != 0 {
		t.Fatalf("取消后 waiting 应为 0，实际 %d", st.Waiting)
	}
	p.Release()
	if st := p.Stats(); st.InUse != 0 {
		t.Fatalf("释放后 in_use 应为 0，实际 %d", st.InUse)
	}
}

// TestLaneReclaimsStaleLease 验证租约回收：槽被占着不还（hook 链断掉的形态），
// 超过 maxLease 后下一次 Acquire 能把它回收，不会永久卡死。
func TestLaneReclaimsStaleLease(t *testing.T) {
	p := NewPolicy(1, 0, false)
	_ = p.Acquire(context.Background())
	// 手工把租约时间推到 maxLease 之前
	p.mu.Lock()
	p.leases[0] = time.Now().Add(-maxLease - time.Minute)
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		_ = p.Acquire(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("陈旧租约没有被回收，闸门卡死")
	}
	if st := p.Stats(); st.Reclaimed == 0 {
		t.Fatal("reclaimed_total 应该 > 0")
	}
}

// TestClassifyBruteForce 覆盖真实命令形态：该拦的拦、少量样本放行。
func TestClassifyBruteForce(t *testing.T) {
	cases := []struct {
		cmd     string
		blocked bool
		why     string
	}{
		// 该拦
		{"hydra -l admin -P /usr/share/wordlists/rockyou.txt ssh://10.0.0.1", true, "hydra + 字典"},
		{"medusa -h 10.0.0.1 -u root -P pass.txt -M ssh", true, "medusa + 字典"},
		{"ffuf -w /usr/share/wordlists/dirb/common.txt -u https://t/FUZZ", true, "目录爆破字典"},
		{"gobuster dir -u https://t -w /root/list.txt", true, "gobuster 字典"},
		{"for i in $(seq 1 10000); do curl -d \"pin=$i\" https://t/login; done", true, "本地循环 10000 次"},
		{"for i in {1000..9999}; do ./decrypt.sh $i; done", true, "本地循环解密"},
		{"while read p; do curl -u admin:$p https://t/; done < pass.txt", true, "读字典逐条尝试"},

		// 该放行：少量样本 / 无害
		{"for i in 1 2 3; do curl -d \"pin=$i\" https://t/login; done", false, "3 次样本"},
		{"for i in {1..5}; do echo $i; done", false, "5 次以内"},
		{"curl -u admin:admin123 https://t/", false, "单次口令验证"},
		{"hydra --help", false, "看帮助"},
		{"nmap -sV -p 80,443 10.0.0.1", false, "普通扫描"},
		{"echo 'hydra is a tool' > notes.md", false, "只是提到工具名"},
		{"ffuf -h", false, "看帮助"},
		{"", false, "空命令"},
	}
	for _, c := range cases {
		got, why := ClassifyBruteForce(c.cmd, 5)
		if got != c.blocked {
			t.Errorf("%s\n  命令: %s\n  期望 blocked=%v，实际 %v（%s）", c.why, c.cmd, c.blocked, got, why)
		}
		if got && strings.TrimSpace(why) == "" {
			t.Errorf("%s: 拦截必须给出原因", c.why)
		}
	}
}

// TestPolicyRuntimeToggle 验证运行期改开关立即生效（设置页改完不用重启）。
func TestPolicyRuntimeToggle(t *testing.T) {
	p := NewPolicy(2, 0, true)
	if !p.BruteForceBlockEnabled() {
		t.Fatal("初始应为开启")
	}
	p.SetBruteForceBlock(false)
	if p.BruteForceBlockEnabled() {
		t.Fatal("关掉后应返回 false")
	}
	p.SetMax(5)
	if st := p.Stats(); st.Max != 5 {
		t.Fatalf("Max 应为 5，实际 %d", st.Max)
	}
}

// TestLaneBatchCancelAndDirectHandoff 验证 1000 并发下批量 ctx 取消不会泄漏槽位或等待计数，
// 且取消时若恰好已过户槽位会正确顺延给下一个等待者。
func TestLaneBatchCancelAndDirectHandoff(t *testing.T) {
	p := NewPolicy(8, 0, false)
	for i := 0; i < 8; i++ {
		if err := p.Acquire(context.Background()); err != nil {
			t.Fatalf("seed acquire %d: %v", i, err)
		}
	}

	const cancelN = 500
	const keepN = 200
	ctx, cancel := context.WithCancel(context.Background())

	var canceledDone atomic.Int32
	var keptDone atomic.Int32
	var wg sync.WaitGroup

	for i := 0; i < cancelN; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Acquire(ctx); err == nil {
				p.Release()
			} else {
				canceledDone.Add(1)
			}
		}()
	}
	for i := 0; i < keepN; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Acquire(context.Background()); err != nil {
				t.Errorf("keep acquire failed: %v", err)
				return
			}
			keptDone.Add(1)
			p.Release()
		}()
	}

	// 等大部分进入队列后同时取消 + 释放初始槽，专门压 cancel 与 direct handoff 竞态
	time.Sleep(15 * time.Millisecond)
	cancel()
	for i := 0; i < 8; i++ {
		p.Release()
	}
	wg.Wait()

	if keptDone.Load() != keepN {
		t.Fatalf("keep workers completed %d/%d", keptDone.Load(), keepN)
	}
	st := p.Stats()
	if st.InUse != 0 || st.Waiting != 0 {
		t.Fatalf("leak after batch cancel: inUse=%d waiting=%d", st.InUse, st.Waiting)
	}
}

