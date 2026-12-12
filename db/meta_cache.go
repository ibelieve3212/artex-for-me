package db

import (
	"sync"
	"time"
)

// metaCache 是进程内轻型元数据短 TTL 缓存，专门挡掉高并发 worker（例如 1000
// workers 同时起跑）对只读配置表的读放大（settings / agents / current_prompt /
// tools / agent_visibility / mcp_servers）。
//
// 写路径在写库成功时立即失效对应键（同进程实时一致），TTL 兜底外部进程/直接
// 改库场景；单次热路径读取只做一次 RLock + map 查找，零 DB 往返。
//
// 防击穿（singleflight）：同 key 过期或冷启动瞬间 1000 个 worker 同时 miss 时，
// 仅放行 1 个回源 DB，其余 999 个原地等结果复用，彻底消灭连接池惊群排队。
type metaCache struct {
	mu           sync.RWMutex
	settings     map[string]cachedSetting
	agents       map[string]cachedAgent
	prompts      map[int64]cachedPrompt
	tools        cachedTools
	skillNames   map[int64]cachedStringSlice
	visibleIDs   map[visKey]cachedInt64Slice
	mcpList      cachedMCPList
	constraints  map[int64]cachedConstraints
	taskCoverage map[int64]cachedBool

	sfMu sync.Mutex
	sf   map[string]*sfCall
}

type sfCall struct {
	done chan struct{}
	val  any
	err  error
}

// singleflightDo 合并同 key 并发回源：只执行一次 fn，结果共享给全部并发等待者。
func (c *metaCache) singleflightDo(key string, fn func() (any, error)) (any, error) {
	if c == nil {
		return fn()
	}
	c.sfMu.Lock()
	if c.sf == nil {
		c.sf = map[string]*sfCall{}
	}
	if call, ok := c.sf[key]; ok {
		c.sfMu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &sfCall{done: make(chan struct{})}
	c.sf[key] = call
	c.sfMu.Unlock()

	defer func() {
		close(call.done)
		c.sfMu.Lock()
		delete(c.sf, key)
		c.sfMu.Unlock()
	}()

	call.val, call.err = fn()
	return call.val, call.err
}

type cachedConstraints struct {
	rows []Constraint
	exp  time.Time
}

type cachedBool struct {
	val bool
	exp time.Time
}

type visKey struct {
	agentID int64
	kind    string
}

type cachedSetting struct {
	val string
	ok  bool
	exp time.Time
}

type cachedAgent struct {
	agent *Agent
	exp   time.Time
}

type cachedPrompt struct {
	text string
	exp  time.Time
}

type cachedTools struct {
	rows []*Tool
	set  bool
	exp  time.Time
}

type cachedStringSlice struct {
	vals []string
	exp  time.Time
}

type cachedInt64Slice struct {
	vals []int64
	exp  time.Time
}

type cachedMCPList struct {
	rows []*MCPServer
	set  bool
	exp  time.Time
}

const metaCacheTTL = 30 * time.Second

func newMetaCache() *metaCache {
	return &metaCache{
		settings:     map[string]cachedSetting{},
		agents:       map[string]cachedAgent{},
		prompts:      map[int64]cachedPrompt{},
		skillNames:   map[int64]cachedStringSlice{},
		visibleIDs:   map[visKey]cachedInt64Slice{},
		constraints:  map[int64]cachedConstraints{},
		taskCoverage: map[int64]cachedBool{},
	}
}

func (c *metaCache) getSetting(key string) (val string, ok, hit bool) {
	if c == nil {
		return "", false, false
	}
	now := time.Now()
	c.mu.RLock()
	e, exists := c.settings[key]
	c.mu.RUnlock()
	if !exists || now.After(e.exp) {
		return "", false, false
	}
	return e.val, e.ok, true
}

func (c *metaCache) setSetting(key, val string, ok bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.settings[key] = cachedSetting{val: val, ok: ok, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateSetting(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.settings, key)
	c.mu.Unlock()
}

func (c *metaCache) getAgent(key string) (*Agent, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e, exists := c.agents[key]
	c.mu.RUnlock()
	if !exists || now.After(e.exp) {
		return nil, false
	}
	if e.agent == nil {
		return nil, true
	}
	cp := *e.agent
	if e.agent.LLMProfileID != nil {
		v := *e.agent.LLMProfileID
		cp.LLMProfileID = &v
	}
	return &cp, true
}

func (c *metaCache) setAgent(key string, a *Agent) {
	if c == nil {
		return
	}
	var cp *Agent
	if a != nil {
		v := *a
		if a.LLMProfileID != nil {
			pid := *a.LLMProfileID
			v.LLMProfileID = &pid
		}
		cp = &v
	}
	c.mu.Lock()
	c.agents[key] = cachedAgent{agent: cp, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateAgent(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if key == "" {
		clear(c.agents)
	} else {
		delete(c.agents, key)
	}
	c.mu.Unlock()
}

func (c *metaCache) getPrompt(agentID int64) (string, bool) {
	if c == nil {
		return "", false
	}
	now := time.Now()
	c.mu.RLock()
	e, exists := c.prompts[agentID]
	c.mu.RUnlock()
	if !exists || now.After(e.exp) {
		return "", false
	}
	return e.text, true
}

func (c *metaCache) setPrompt(agentID int64, text string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.prompts[agentID] = cachedPrompt{text: text, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidatePrompt(agentID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if agentID == 0 {
		clear(c.prompts)
	} else {
		delete(c.prompts, agentID)
	}
	c.mu.Unlock()
}

func (c *metaCache) getTools() ([]*Tool, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e := c.tools
	c.mu.RUnlock()
	if !e.set || now.After(e.exp) {
		return nil, false
	}
	out := make([]*Tool, len(e.rows))
	for i, row := range e.rows {
		cp := *row
		out[i] = &cp
	}
	return out, true
}

func (c *metaCache) setTools(rows []*Tool) {
	if c == nil {
		return
	}
	cp := make([]*Tool, len(rows))
	for i, row := range rows {
		r := *row
		cp[i] = &r
	}
	c.mu.Lock()
	c.tools = cachedTools{rows: cp, set: true, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateTools() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.tools = cachedTools{}
	c.mu.Unlock()
}

func (c *metaCache) getSkillNames(agentID int64) ([]string, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e, exists := c.skillNames[agentID]
	c.mu.RUnlock()
	if !exists || now.After(e.exp) {
		return nil, false
	}
	out := make([]string, len(e.vals))
	copy(out, e.vals)
	return out, true
}

func (c *metaCache) setSkillNames(agentID int64, vals []string) {
	if c == nil {
		return
	}
	cp := make([]string, len(vals))
	copy(cp, vals)
	c.mu.Lock()
	c.skillNames[agentID] = cachedStringSlice{vals: cp, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateSkillNames(agentID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if agentID == 0 {
		clear(c.skillNames)
	} else {
		delete(c.skillNames, agentID)
	}
	c.mu.Unlock()
}

func (c *metaCache) getVisibleIDs(agentID int64, kind string) ([]int64, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e, exists := c.visibleIDs[visKey{agentID: agentID, kind: kind}]
	c.mu.RUnlock()
	if !exists || now.After(e.exp) {
		return nil, false
	}
	out := make([]int64, len(e.vals))
	copy(out, e.vals)
	return out, true
}

func (c *metaCache) setVisibleIDs(agentID int64, kind string, vals []int64) {
	if c == nil {
		return
	}
	cp := make([]int64, len(vals))
	copy(cp, vals)
	c.mu.Lock()
	c.visibleIDs[visKey{agentID: agentID, kind: kind}] = cachedInt64Slice{vals: cp, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateVisibleIDs(agentID int64, kind string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if agentID == 0 {
		clear(c.visibleIDs)
	} else {
		delete(c.visibleIDs, visKey{agentID: agentID, kind: kind})
	}
	c.mu.Unlock()
}

func (c *metaCache) getMCPList() ([]*MCPServer, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e := c.mcpList
	c.mu.RUnlock()
	if !e.set || now.After(e.exp) {
		return nil, false
	}
	out := make([]*MCPServer, len(e.rows))
	for i, r := range e.rows {
		cp := *r
		out[i] = &cp
	}
	return out, true
}

func (c *metaCache) setMCPList(rows []*MCPServer) {
	if c == nil {
		return
	}
	cp := make([]*MCPServer, len(rows))
	for i, r := range rows {
		v := *r
		cp[i] = &v
	}
	c.mu.Lock()
	c.mcpList = cachedMCPList{rows: cp, set: true, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateMCPList() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.mcpList = cachedMCPList{}
	c.mu.Unlock()
}

func (c *metaCache) getConstraints(expID int64) ([]Constraint, bool) {
	if c == nil {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	e, ok := c.constraints[expID]
	c.mu.RUnlock()
	if !ok || now.After(e.exp) {
		return nil, false
	}
	out := make([]Constraint, len(e.rows))
	copy(out, e.rows)
	return out, true
}

func (c *metaCache) setConstraints(expID int64, rows []Constraint) {
	if c == nil {
		return
	}
	cp := make([]Constraint, len(rows))
	copy(cp, rows)
	c.mu.Lock()
	c.constraints[expID] = cachedConstraints{rows: cp, exp: time.Now().Add(metaCacheTTL)}
	c.mu.Unlock()
}

func (c *metaCache) invalidateConstraints(expID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if expID == 0 {
		clear(c.constraints)
	} else {
		delete(c.constraints, expID)
	}
	c.mu.Unlock()
}

func (c *metaCache) getTaskCoverage(taskID int64) (bool, bool) {
	if c == nil {
		return false, false
	}
	now := time.Now()
	c.mu.RLock()
	e, ok := c.taskCoverage[taskID]
	c.mu.RUnlock()
	if !ok || now.After(e.exp) {
		return false, false
	}
	return e.val, true
}

func (c *metaCache) setTaskCoverage(taskID int64, val bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.taskCoverage[taskID] = cachedBool{val: val, exp: time.Now().Add(30 * time.Second)}
	c.mu.Unlock()
}

// InvalidateMetaCache 清空所有元数据短缓存（供测试或批量改表后调用）。
func (d *DB) InvalidateMetaCache() {
	if d == nil || d.meta == nil {
		return
	}
	d.meta.mu.Lock()
	clear(d.meta.settings)
	clear(d.meta.agents)
	clear(d.meta.prompts)
	d.meta.tools = cachedTools{}
	clear(d.meta.skillNames)
	clear(d.meta.visibleIDs)
	d.meta.mcpList = cachedMCPList{}
	clear(d.meta.constraints)
	clear(d.meta.taskCoverage)
	d.meta.mu.Unlock()
}
