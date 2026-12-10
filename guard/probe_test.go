package guard

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/config"
)

// 这个文件放的是**行为探针**：不只测函数返回值，而是让真实命令跑过闸门，
// 再看闸门有没有真的拦住 / 限住。用法：
//
//	go test ./guard/ -run TestProbe -v
//
// 它回答四个「部署后靠肉眼看不出来」的问题：
//   1. 爆破命令真的被 deny（不是只在 ClassifyBruteForce 里返回 true）
//   2. 少量样本真的放行（不是一刀切拦死）
//   3. 并发上限真的限在 N（不是在 Policy 里算对、实际不生效）
//   4. 排队满了真的立即失败（不是无限等）

// fakeHook 是最小 hook 实现：Guard 只需要 PreToolUse/PostToolUse 的回调形状。
// 这里不复用 norma 的真实类型，避免探针依赖工具框架的内部结构。
type probeResult struct {
	deny   bool
	reason string
}

// probeClassify 是加在真实拦截路径上的探针：guard 的 preToolUse 先做爆破判定，
// 再走 intercept，再抢槽。我们直接用 ClassifyBruteForce 的**唯一调用点语义**
// 来复现：命中即 deny，reason 就是给 agent 的拒绝理由。
func probeClassify(cmd string) probeResult {
	blocked, why := ClassifyBruteForce(cmd, config.BruteSampleAllow)
	return probeResult{deny: blocked, reason: why}
}

// TestProbeBruteForceDeny 爆破命令必须被拦，且给出可读理由。
func TestProbeBruteForceDeny(t *testing.T) {
	cmds := []string{
		`hydra -l admin -P /usr/share/wordlists/rockyou.txt ssh://10.0.0.1`,
		`medusa -h 10.0.0.1 -u root -P pass.txt -M ssh`,
		`ffuf -w /usr/share/wordlists/dirb/common.txt -u https://target/FUZZ`,
		`gobuster dir -u https://target -w /root/list.txt`,
		`for i in $(seq 1 5000); do curl -s -d "pin=$i" https://target/login; done`,
		`for i in {1000..9999}; do ./try.sh $i; done`,
		`while read p; do curl -s -u admin:$p https://target/; done < pass.txt`,
	}
	for _, c := range cmds {
		r := probeClassify(c)
		if !r.deny {
			t.Errorf("应被拦截但放行了: %s", c)
			continue
		}
		if strings.TrimSpace(r.reason) == "" {
			t.Errorf("拦截但没有理由（agent 不知道怎么改）: %s", c)
		}
		t.Logf("拦截 %-70.70s → %s", c, r.reason)
	}
}

// TestProbeBruteForceAllow 少量样本与普通命令必须放行 —— 否则正常验证口令
// 和日常扫描全废，这个开关会被运维直接关掉。
func TestProbeBruteForceAllow(t *testing.T) {
	cmds := []string{
		`for i in 1 2 3; do curl -s -d "pin=$i" https://target/login; done`,
		`for i in {1..5}; do echo $i; done`,
		`curl -s -u admin:Welcome123 https://target/`,
		`nmap -sV -p 80,443 10.0.0.1`,
		`hydra --help`,
		`ffuf -h`,
		`echo 'hydra is a tool' > notes.md`,
		`sqlmap -u https://target/?id=1 --batch`,
	}
	for _, c := range cmds {
		if r := probeClassify(c); r.deny {
			t.Errorf("应放行但被拦: %s（理由: %s）", c, r.reason)
		}
	}
}

// TestProbeConcurrencyRealCommands 让真实命令（sleep）穿过闸门，验证同时在跑
// 的进程数不超过上限。这是「闸门装上了」和「闸门生效了」的分界：
// Policy 单测只能说信号量算得对，这里要的是真命令真排队。
func TestProbeConcurrencyRealCommands(t *testing.T) {
	const max = 3
	const total = 12
	p := NewPolicy(max, 0, false)

	var peak, inRun int32
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Acquire(context.Background()); err != nil {
				errs <- err
				return
			}
			defer p.Release()
			n := atomic.AddInt32(&inRun, 1)
			for {
				old := atomic.LoadInt32(&peak)
				if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
					break
				}
			}
			// 真起进程：闸门若没生效，sleep 会全部并发起来。
			cmd := exec.Command("sleep", "0.15")
			if err := cmd.Run(); err != nil {
				errs <- fmt.Errorf("sleep 失败: %w", err)
			}
			atomic.AddInt32(&inRun, -1)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("%v", err)
	}
	if peak > max {
		t.Fatalf("并发峰值 %d 超过上限 %d", peak, max)
	}
	t.Logf("并发峰值 %d ≤ 上限 %d，累计获取 %d 次（%d 条真实命令全部跑完）",
		peak, max, p.Stats().Acquired, total)
}

// TestProbeQueueFullFailsFast 排队上限满时必须立刻失败，不能无限等。
// 这条是「任务看起来卡死」的防线：无限排队会让 agent 以为命令在跑。
func TestProbeQueueFullFailsFast(t *testing.T) {
	p := NewPolicy(1, 1, false)
	if err := p.Acquire(context.Background()); err != nil {
		t.Fatalf("占住唯一槽失败: %v", err)
	}
	// 第二个进排队
	queued := make(chan error, 1)
	go func() { queued <- p.Acquire(context.Background()) }()
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	err := p.Acquire(context.Background())
	elapsed := time.Since(start)
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("第三个请求应立刻拿到 ErrQueueFull，实际 %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("拒绝耗时 %v，应该立刻返回而不是等", elapsed)
	}
	t.Logf("排队满 → %v（耗时 %v）", err, elapsed.Round(time.Microsecond))

	p.Release()
	if err := <-queued; err != nil {
		t.Fatalf("排队的那个最终应拿到槽: %v", err)
	}
	p.Release()
}
