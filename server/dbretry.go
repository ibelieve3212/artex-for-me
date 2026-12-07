package server

import "time"

// retryDB 给启动/首屏阶段的数据库读取做短重试。服务刚起来时多个 goroutine
// （MCP 自动发现、技能索引、页面首屏）同时建连，Windows 上偶发
// "connection attempt failed"，一次失败就会让 MCP 工具缓存为空、技能列表缺项，
// 而且不会自愈。三次短退避足够跨过这个窗口。
func retryDB[T any](fn func() (T, error)) (T, error) {
	var (
		zero T
		err  error
	)
	for i := 0; i < 3; i++ {
		var v T
		if v, err = fn(); err == nil {
			return v, nil
		}
		time.Sleep(time.Duration(150*(i+1)) * time.Millisecond)
	}
	return zero, err
}
