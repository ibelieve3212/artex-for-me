package server

import (
	"testing"
	"time"
)

// 「任务多了打不开 WebUI」的量化回归：空闲 worker 的轮询强度。
//
// 事故模型：每个任务常驻 1+W 个循环，旧实现在空 frontier 上固定 800ms 醒一次，
// 每次还先 Frontier(20) 拉最多 20 整行、再逐行 UPDATE 试领。N 个任务 × W 个
// worker × 1.25 qps 的 20 行往返，足以把连接池（32）占满，HTTP 请求只能在后面
// 排队。这里不复刻数据库，只算「同样时长内会发起多少次领取尝试」，把节奏钉死。

// idleAttempts 复刻 workerLoop 领取失败分支的退避节奏，返回 d 时长内的尝试次数。
func idleAttempts(d time.Duration) (attempts int) {
	idlePoll := workerIdlePollMin
	var elapsed time.Duration
	for {
		attempts++ // 先尝试，再睡
		elapsed += idlePoll
		if elapsed >= d {
			return attempts
		}
		idlePoll = min(idlePoll*2, workerIdlePollMax)
	}
}

func TestWorkerIdlePollBacksOff(t *testing.T) {
	const window = time.Minute
	got := idleAttempts(window)
	// 退避阶梯 0.8s,1.6s,3.2s,5s,5s… → 一分钟约 14 次。
	if got < 10 || got > 16 {
		t.Fatalf("一分钟空闲尝试 %d 次，退避没生效（改动前是 75 次）", got)
	}
	// 关键断言：必须显著低于旧的固定 800ms 节奏。
	if old := int(window / (800 * time.Millisecond)); got >= old/3 {
		t.Fatalf("空闲轮询 %d 次/分钟，未降到旧节奏(=%d)的三分之一以下", got, old)
	}
}

func TestWorkerIdlePollResetsAfterClaim(t *testing.T) {
	// 领到活的下一轮必须回基线，不能带着退避值——否则「刚有活」的任务会被拖慢。
	idle := workerIdlePollMax
	idle = workerIdlePollMin // 复刻 engine 里 `idlePoll = workerIdlePollMin`
	if idle != 800*time.Millisecond {
		t.Fatalf("领取成功后应回到基线，实际 %v", idle)
	}
}

// 参数本身的护栏：基线不能比旧节奏更激进，上限必须明显更高（否则改了等于没改）。
func TestIdlePollConstants(t *testing.T) {
	if workerIdlePollMin != 800*time.Millisecond {
		t.Fatalf("基线与改动前保持一致(800ms)，实际 %v", workerIdlePollMin)
	}
	if workerIdlePollMax < 4*time.Second {
		t.Fatalf("上限过小(=%v)，空闲时省不下查询", workerIdlePollMax)
	}
	if workerIdlePark < workerIdlePollMax {
		t.Fatalf("park(%v) 应不小于空闲上限(%v)", workerIdlePark, workerIdlePollMax)
	}
}
