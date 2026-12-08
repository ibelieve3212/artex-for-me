package agent

// 蜜罐静态识别层在 agent 侧的挂点与 planner 处置纪律。
//
//   - evaluateHoneypot：service 资产落库后跑 honeydetect 签名评估，score 过阈值时
//     回写资产 honeypot_score/evidence（db.SetHoneypotScore，取更高分 + 证据去重），
//     并写一条 fact 进探索图锚定该资产，让 planner 每轮态势可见。
//     全部 best-effort：失败不影响资产登记主流程。
//
//   - plannerHoneypotRules：处置纪律，作为代码固定尾追加到 plannerSystem，
//     不可被 DB 里的正文覆盖 —— 这段是硬约束，不是提示词建议。

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/honeydetect"
)

// honeypotFactThreshold 是「值得写一条 fact 告诉 planner」的分数下限。
//
// 低于它的命中只记在资产行的 evidence 里，不推结论。原因：签名库里有几条
// 本质上是「默认 banner」（比如老 Ubuntu Apache 的 Server 头），真实目标上
// 也常见。把这些也写成 fact，planner 会以为发现了蜜罐而降低对真实目标的
// 交互强度 —— 那是把防守方的谨慎变成攻击方的损失。
const honeypotFactThreshold = 0.6

// plannerHoneypotRules 是 planner 的蜜罐处置纪律，追加在系统提示尾部。
//
// 核心是「单信号降级、双信号封锁」：静态签名只说明像，说明不了是。
const plannerHoneypotRules = `

**蜜罐处置纪律（不可编辑）**：
1. 态势里的 honeypot_assets 是静态签名命中的疑似蜜罐资产，属【单信号】：对它们**降级交互** —— 只用被动/只读手段继续观察，**不投递工具/载荷、不爆破、不利用**；仅凭单信号不得封锁方向。
2. 只有【双信号命中】（静态签名 + 行为/登录后特征，如 /proc/meminfo 连读不变、ps 时间戳固定、egress 回连声称成功却无流量到达）才判定确认蜜罐，**停止在该方向派意图**；涉及反制型（MySQL 读客户端文件、客户端诱导）时，连客户端连接都不发起。
3. 疑似蜜罐资产上已有意图在跑的，让它以最低交互收尾，不追加高价值动作；侦察与利用资源优先投向无蜜罐信号的方向。
4. 全阴性【不等于】非蜜罐（高交互/加固蜜罐对自动化识别免疫）：对无信号目标同样不投放高价值 exploit、控制噪声。`

// honeypotConfidence 把评分映射到处置档。
//
// 只有过了 fact 阈值才有档位可言 —— 低于阈值的命中没有档位（返回空串），
// 调用方据此决定不写 fact。私有 fork 的版本没有这个下限，0.1 分也会被标成
// medium 推给 planner，等于用弱信号制造噪声。
func honeypotConfidence(score float64) string {
	switch {
	case score >= 0.9:
		return "high"
	case score >= honeypotFactThreshold:
		return "medium"
	default:
		return ""
	}
}

// evaluateHoneypot 是 service 资产落库后的签名评分挂点。
// best-effort：任何失败都只影响蜜罐标记，不影响资产登记。
func (t *ToolSet) evaluateHoneypot(assetID int64, v honeydetect.ServiceView) {
	ScoreAsset(t.as, t.ts, t.worker, t.taskID, assetID, v)
}

// ScoreAsset 是蜜罐评分入口，工具路径与 HTTP API 路径共用。
//
// 为什么抽成独立函数而不是只留 ToolSet 方法：资产有三条落库路径（worker 的
// insert_assets、httpx 异步回写、UI/API 手动登记）。只在工具路径上挂评分，
// 手动添加的资产会永远 honeypot_score=0 —— 同一个资产从不同入口进来，判定
// 结果不一样，这种不一致比不评分更糟。
//
// ts/worker/taskID 允许为空：为空时只写资产行，不写探索图 fact。UI 手动登记
// 时通常拿不到这些上下文，但分数本身仍然有效。
func ScoreAsset(as *db.AssetStore, ts *db.ExplorationStore, worker string, taskID, assetID int64, v honeydetect.ServiceView) {
	if assetID <= 0 {
		return
	}
	score, evidence := honeydetect.Evaluate(v)
	if score <= 0 {
		return
	}
	// 分数和证据总是落库（哪怕低于阈值）—— 证据留着，将来换了签名库或
	// 复核时能看出当时看到了什么。
	if as != nil {
		_ = as.SetHoneypotScore(assetID, score, evidence)
	}
	if score < honeypotFactThreshold {
		return // 弱信号不推结论
	}
	if ts == nil || taskID <= 0 {
		return
	}
	conf := honeypotConfidence(score)
	payload := map[string]any{
		"summary": fmt.Sprintf("疑似蜜罐资产 #%d：静态签名命中（score=%.2f, %s）", assetID, score, conf),
		"detail": "命中签名: " + strings.Join(evidence, "; ") +
			"。处置：单信号只降级交互（被动/只读），不投递/不爆破/不利用；双信号命中才封锁方向。",
		// 签名匹配是对 banner/title/证书的直接观察 → observed。
		"confidence":          "observed",
		"honeypot_score":      score,
		"honeypot_confidence": conf,
		"honeypot_signatures": evidence,
	}
	_, _ = ts.AddNode(db.KindFact, payload, 5, "confirmed", worker, []int64{assetID})
}

// urlPort 从 URL 取端口（缺省按 scheme 推断），取不到返回 0。
func urlPort(raw string) int {
	u, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	if p := u.Port(); p != "" {
		var n int
		if _, err := fmt.Sscanf(p, "%d", &n); err == nil {
			return n
		}
		return 0
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return 80
	case "https":
		return 443
	}
	return 0
}

// SetHoneypotSignaturesPath 装配签名库路径（server 启动时调用）。
// dataDir 为空时不动，让引擎留在默认相对路径上。
func SetHoneypotSignaturesPath(dataDir string) {
	if dataDir == "" {
		return
	}
	honeydetect.SetSignaturesPath(filepath.Join(dataDir, "signatures", "honeypot.json"))
}
