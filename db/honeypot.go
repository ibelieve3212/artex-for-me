package db

import (
	"encoding/json"
)

// SetHoneypotScore 把一次签名评估的结果写回资产：分数取【历史最高】，
// 证据合并去重。
//
// 为什么取最高分而不是覆盖：同一个资产会被多轮、多个 worker 反复登记
// （insert_assets / httpx 回写 / 复测）。某一轮只拿到端口没有 banner，
// 评估结果自然是 0 分，覆盖的话会把上一轮的高分抹掉，疑似蜜罐标记时有时无。
//
// 为什么不累加：分数不是计数，是「像蜜罐的程度」。累加会让一个被登记 5 次的
// 普通资产变成 3.0 分，语义就崩了。
func (s *AssetStore) SetHoneypotScore(assetID int64, score float64, evidence []string) error {
	if assetID <= 0 || score <= 0 {
		return nil
	}
	var curScore float64
	var curEvidence string
	if err := s.db.QueryRow(
		`SELECT honeypot_score, COALESCE(honeypot_evidence,'') FROM assets WHERE id = $1`,
		assetID).Scan(&curScore, &curEvidence); err != nil {
		return err
	}
	merged := MergeHoneypotEvidence(curEvidence, evidence)
	if score < curScore {
		score = curScore
	}
	if score == curScore && merged == curEvidence {
		return nil // 没有新信息，不写库
	}
	_, err := s.db.Exec(
		`UPDATE assets SET honeypot_score = $2, honeypot_evidence = $3 WHERE id = $1`,
		assetID, score, merged)
	return err
}

// MergeHoneypotEvidence 把新命中证据合并进已有证据（JSON 数组文本），去重。
// 旧值不是合法 JSON 数组时按「无旧值」处理，不丢新证据。
func MergeHoneypotEvidence(existing string, add []string) string {
	var items []string
	if existing != "" {
		_ = json.Unmarshal([]byte(existing), &items)
	}
	seen := make(map[string]bool, len(items)+len(add))
	for _, it := range items {
		seen[it] = true
	}
	for _, it := range add {
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		items = append(items, it)
	}
	if len(items) == 0 {
		return ""
	}
	b, err := json.Marshal(items)
	if err != nil {
		return existing
	}
	return string(b)
}

// HoneypotAsset 是一行「疑似蜜罐」资产摘要，给 planner 态势注入用。
type HoneypotAsset struct {
	ID       int64   `json:"id"`
	Label    string  `json:"label"` // url，否则 host:port
	Score    float64 `json:"score"`
	Evidence string  `json:"evidence"`
}

// HoneypotAssetsByTask 返回该任务名下评分 > 0 的资产，按分数降序。
// 只给「有信号」的：全阴性不等于非蜜罐，把 0 分资产列出来没有信息量。
func (s *AssetStore) HoneypotAssetsByTask(taskID int64, limit int) ([]HoneypotAsset, error) {
	if taskID <= 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
SELECT id, COALESCE(url,''), COALESCE(domain,''), COALESCE(ip,''), port,
       honeypot_score, COALESCE(honeypot_evidence,'')
FROM assets
WHERE task_ids @> ARRAY[$1]::bigint[] AND honeypot_score > 0
ORDER BY honeypot_score DESC, id DESC
LIMIT $2`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HoneypotAsset
	for rows.Next() {
		var h HoneypotAsset
		var urlv, domain, ip string
		var port *int
		if err := rows.Scan(&h.ID, &urlv, &domain, &ip, &port, &h.Score, &h.Evidence); err != nil {
			return nil, err
		}
		switch {
		case urlv != "":
			h.Label = urlv
		case domain != "" && port != nil:
			h.Label = domain + ":" + itoa(int64(*port))
		case domain != "":
			h.Label = domain
		case ip != "" && port != nil:
			h.Label = ip + ":" + itoa(int64(*port))
		default:
			h.Label = ip
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
