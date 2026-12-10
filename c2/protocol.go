package c2

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 协议：beacon 端与服务端交换的明文 JSON。
//
//	checkin  beacon → server：身份 + 主机信息
//	beacon   server → beacon：本次心跳要执行的任务列表（最多 N 条）
//	result   beacon → server：任务结果
//
// 所有方向都套 Envelope 信封；HTTP 下 body 为 {"d":"<信封>"}，TCP 下为
// 长度前缀帧里的同样 JSON。

const (
	TypeCheckin = "checkin"
	TypeBeacon  = "beacon"
	TypeResult  = "result"
)

// ImplantInfo 是 beacon 自报的主机信息。
type ImplantInfo struct {
	UUID        string `json:"uuid"`
	Hostname    string `json:"hostname"`
	Username    string `json:"username"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	PID         int    `json:"pid"`
	ProcessName string `json:"process_name"`
	IsAdmin     bool   `json:"is_admin"`
	InternalIP  string `json:"internal_ip"`
	SleepSecs   int    `json:"sleep_secs"`
}

// Message 是统一信封内容。
type Message struct {
	Type      string       `json:"type"`
	Token     string       `json:"token,omitempty"`      // 仅 checkin（新会话首帧）
	SessionID int64        `json:"session_id,omitempty"` // beacon/result 带上服务端会话 id
	Implant   *ImplantInfo `json:"implant,omitempty"`
	Tasks     []TaskMsg    `json:"tasks,omitempty"`
	Results   []ResultMsg  `json:"results,omitempty"`
	// ServerTime 便于 beacon 校准；Unix 秒。
	ServerTime int64 `json:"server_time,omitempty"`
}

type TaskMsg struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"` // shell | sleep | exit | upload | download
	Command string `json:"command,omitempty"`
	Path    string `json:"path,omitempty"`
	Data    string `json:"data,omitempty"` // base64（upload）
	Arg     int    `json:"arg,omitempty"`  // sleep 秒数
}

type ResultMsg struct {
	ID     int64  `json:"id"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
	Status string `json:"status,omitempty"` // success | failed
}

// DecodeMessage 解出信封里的 JSON。
func DecodeMessage(plain []byte) (*Message, error) {
	var m Message
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, fmt.Errorf("协议 JSON 解析失败: %w", err)
	}
	if strings.TrimSpace(m.Type) == "" {
		return nil, fmt.Errorf("协议缺少 type")
	}
	return &m, nil
}

func EncodeMessage(m *Message) ([]byte, error) {
	if m.ServerTime == 0 {
		m.ServerTime = time.Now().Unix()
	}
	return json.Marshal(m)
}

// MaxTasksPerBeacon 单次心跳最多下发的任务数（防一次拉爆）。
const MaxTasksPerBeacon = 10

// 危险任务类型：必须走 intercept 审批队列（与既定前提一致）。
var dangerousTaskTypes = map[string]bool{
	"upload":   true,
	"download": true,
	"exit":     true,
	"kill":     true,
	"persist":  true,
	"selfdel":  true,
}

// TaskNeedsApproval 判断任务类型是否需要人工审批。
func TaskNeedsApproval(taskType string) bool {
	return dangerousTaskTypes[strings.ToLower(strings.TrimSpace(taskType))]
}
