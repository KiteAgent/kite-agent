// Package stats 是按天/按会话/按模型的用量账本。
//
// **字段形状对齐 DSH 的 mobile-stats.json**（lib/mobile/stats-ledger.cjs），
// 因为手机 App 的统计页读的就是这套：
//
//	USAGE_KEYS = [uncachedInputTokens, cacheReadTokens, cacheWriteTokens,
//	              outputTokens, turns, steps, llmMs, toolMs]
//
// 与 DSH 的分工差异（重要）：
//
//	DSH  = dsh-token-meter 产出原始用量事件 → 插件折叠进账本
//	kite = 我们自己就是宿主，所以在 llm 层产出用量、在这里折叠
//
// 落盘是 JSON（与 DSH 同形），写用临时文件 + rename 保证原子。
package stats

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Version 是账本格式版本。
const Version = 1

// Usage 是一份用量（字段名与 DSH 一致，便于对照与迁移）。
type Usage struct {
	// UncachedInputTokens 是未命中缓存的输入 token
	UncachedInputTokens int64 `json:"uncachedInputTokens"`
	// CacheReadTokens 是命中前缀缓存的输入 token
	CacheReadTokens int64 `json:"cacheReadTokens"`
	// CacheWriteTokens 是写入缓存的 token（LongCat 有该字段时填）
	CacheWriteTokens int64 `json:"cacheWriteTokens"`
	// OutputTokens 是输出 token
	OutputTokens int64 `json:"outputTokens"`
	// Turns 是轮数
	Turns int64 `json:"turns"`
	// Steps 是模型回合数（一次工具调用算一个）
	Steps int64 `json:"steps"`
	// LlmMs 是模型调用累计耗时
	LlmMs int64 `json:"llmMs"`
	// ToolMs 是工具执行累计耗时
	ToolMs int64 `json:"toolMs"`
}

// Add 把另一份用量累加进来。
func (u *Usage) Add(o Usage) {
	u.UncachedInputTokens += o.UncachedInputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
	u.OutputTokens += o.OutputTokens
	u.Turns += o.Turns
	u.Steps += o.Steps
	u.LlmMs += o.LlmMs
	u.ToolMs += o.ToolMs
}

// TotalInput 返回总输入 token。
func (u Usage) TotalInput() int64 { return u.UncachedInputTokens + u.CacheReadTokens }

// Day 是一天的用量。
type Day struct {
	Usage
	// Requests 是请求次数（含工具回环）
	Requests int64 `json:"requests"`
}

// SessionEntry 是单会话累计。
type SessionEntry struct {
	// ID 是会话 id
	ID string `json:"id"`
	// Title 是会话标题
	Title string `json:"title"`
	// Workspace 是工作区名
	Workspace string `json:"workspaceName"`
	// Model 是最近使用的模型
	Model string `json:"model"`
	// Provider 是最近使用的 provider
	Provider string `json:"provider"`
	// Usage 是累计用量
	Usage
	// FirstAt / LastAt 是首末时间（毫秒）
	FirstAt int64 `json:"firstAt"`
	LastAt  int64 `json:"lastAt"`
	// Gone 表示会话已被删除（保留历史账目）
	Gone bool `json:"gone,omitempty"`
}

// ModelEntry 是单模型累计。
type ModelEntry struct {
	// Provider / Model 是标识
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Usage 是累计用量
	Usage
	LastAt int64 `json:"lastAt"`
}

// Ledger 是整本账。
type Ledger struct {
	Version   int                      `json:"version"`
	UpdatedAt int64                    `json:"updatedAt"`
	Days      map[string]*Day          `json:"days"`
	Sessions  map[string]*SessionEntry `json:"sessions"`
	Models    map[string]*ModelEntry   `json:"models"`
}

// emptyLedger 返回初始账本。
func emptyLedger() *Ledger {
	return &Ledger{
		Version:  Version,
		Days:     map[string]*Day{},
		Sessions: map[string]*SessionEntry{},
		Models:   map[string]*ModelEntry{},
	}
}

// Store 是账本存储。
type Store struct {
	mu     sync.Mutex
	path   string
	ledger *Ledger
}

// OpenStore 打开（或创建）账本文件。
func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, ledger: emptyLedger()}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("stats: 创建目录失败: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("stats: 读取账本失败: %w", err)
	}
	var l Ledger
	if err := json.Unmarshal(raw, &l); err != nil {
		// 账本坏了不该让宿主起不来：备份后重建
		_ = os.Rename(path, path+".bad")
		return s, nil
	}
	if l.Days == nil {
		l.Days = map[string]*Day{}
	}
	if l.Sessions == nil {
		l.Sessions = map[string]*SessionEntry{}
	}
	if l.Models == nil {
		l.Models = map[string]*ModelEntry{}
	}
	s.ledger = &l
	return s, nil
}

// Event 是一次用量记录。
type Event struct {
	// SessionID / Title / Workspace 是会话标识
	SessionID string
	Title     string
	Workspace string
	// Provider / Model 是模型标识
	Provider string
	Model    string
	// Usage 是本次用量
	Usage Usage
	// Requests 是本次请求次数
	Requests int64
	// At 是发生时间（毫秒，0 表示现在）
	At int64
}

// Record 记一笔用量。
func (s *Store) Record(ev Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	at := ev.At
	if at == 0 {
		at = time.Now().UnixMilli()
	}
	dayKey := DayKey(at)

	day, ok := s.ledger.Days[dayKey]
	if !ok {
		day = &Day{}
		s.ledger.Days[dayKey] = day
	}
	day.Usage.Add(ev.Usage)
	day.Requests += ev.Requests

	if ev.SessionID != "" {
		se, ok := s.ledger.Sessions[ev.SessionID]
		if !ok {
			se = &SessionEntry{ID: ev.SessionID, FirstAt: at}
			s.ledger.Sessions[ev.SessionID] = se
		}
		se.Usage.Add(ev.Usage)
		se.Title = ev.Title
		se.Workspace = ev.Workspace
		if ev.Model != "" {
			se.Model = ev.Model
			se.Provider = ev.Provider
		}
		if at > se.LastAt {
			se.LastAt = at
		}
		if se.FirstAt == 0 {
			se.FirstAt = at
		}
	}

	if ev.Model != "" {
		key := ev.Provider + "\x00" + ev.Model
		me, ok := s.ledger.Models[key]
		if !ok {
			me = &ModelEntry{Provider: ev.Provider, Model: ev.Model}
			s.ledger.Models[key] = me
		}
		me.Usage.Add(ev.Usage)
		if at > me.LastAt {
			me.LastAt = at
		}
	}

	s.ledger.UpdatedAt = time.Now().UnixMilli()
	return s.Save()
}

// Save 落盘（调用方持锁）。
func (s *Store) Save() error {
	body, err := json.MarshalIndent(s.ledger, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// MarkGone 标记会话已删除（账目保留）。
func (s *Store) MarkGone(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if se, ok := s.ledger.Sessions[sessionID]; ok {
		se.Gone = true
		return s.Save()
	}
	return nil
}

// DayKey 把毫秒时间戳转成 YYYY-MM-DD（本地时区）。
func DayKey(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02")
}

// DayKeyNow 返回当前日期的 key。
func DayKeyNow() string { return DayKey(time.Now().UnixMilli()) }

// Summary 是某个范围的汇总。
type Summary struct {
	// Days 是逐日序列
	Days []DayPoint `json:"days"`
	// Kpi 是区间汇总
	Kpi Kpi `json:"kpi"`
	// Range 是范围词
	Range string `json:"range"`
	// Heatmap 是最近 364 天的热力图
	Heatmap []DayPoint `json:"heatmap,omitempty"`
}

// DayPoint 是逐日数据点。
type DayPoint struct {
	Day string `json:"day"`
	// Requests 是请求数
	Requests int64 `json:"requests"`
	Usage
}

// Kpi 是区间汇总指标。
type Kpi struct {
	Sessions int64 `json:"sessions"`
	Usage
	// ActiveMs 是有活动的天数对应的时间跨度（这里给 0，App 只展示）
	ActiveMs int64 `json:"activeMs"`
	// Days 是有活动的天数
	Days int64 `json:"days"`
}

// RangeList 是六档范围（顺序与 App 标签一致）。
var RangeList = []string{"today", "yesterday", "3d", "7d", "30d", "all"}

// ValidRange 判断范围词是否合法。
func ValidRange(r string) bool {
	for _, v := range RangeList {
		if v == r {
			return true
		}
	}
	return false
}

// Overview 汇总指定范围。
func (s *Store) Overview(rangeKey string, now time.Time) Summary {
	if !ValidRange(rangeKey) {
		rangeKey = "7d"
	}
	s.mu.Lock()
	days := make(map[string]*Day, len(s.ledger.Days))
	for k, v := range s.ledger.Days {
		cp := *v
		days[k] = &cp
	}
	sessionCount := len(s.ledger.Sessions)
	s.mu.Unlock()

	start, end := RangeBounds(rangeKey, now)
	var points []DayPoint
	var kpi Kpi
	first := start
	if rangeKey == "all" && len(days) > 0 {
		// all：从最早的一天开始
		earliest := ""
		for k := range days {
			if earliest == "" || k < earliest {
				earliest = k
			}
		}
		if earliest != "" {
			if t, err := time.ParseInLocation("2006-01-02", earliest, now.Location()); err == nil {
				first = t
			}
		}
	}
	if !first.IsZero() {
		for cursor := first; !cursor.After(end); cursor = cursor.AddDate(0, 0, 1) {
			key := cursor.Format("2006-01-02")
			point := DayPoint{Day: key}
			if d, ok := days[key]; ok {
				point.Usage = d.Usage
				point.Requests = d.Requests
				if d.Requests > 0 || d.Turns > 0 {
					kpi.Days++
				}
				kpi.Usage.Add(d.Usage)
			}
			points = append(points, point)
		}
	}
	kpi.Sessions = int64(sessionCount)
	return Summary{
		Days:    points,
		Kpi:     kpi,
		Range:   rangeKey,
		Heatmap: Heatmap(days, now),
	}
}

// RangeBounds 返回范围的起止日（含端点）。
func RangeBounds(rangeKey string, now time.Time) (time.Time, time.Time) {
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	switch rangeKey {
	case "today":
		return today, today
	case "yesterday":
		y := today.AddDate(0, 0, -1)
		return y, y
	case "3d":
		return today.AddDate(0, 0, -2), today
	case "7d":
		return today.AddDate(0, 0, -6), today
	case "30d":
		return today.AddDate(0, 0, -29), today
	default: // all
		return time.Time{}, today
	}
}

// Heatmap 返回最近 364 天的数据（热力图用，与 range 无关）。
func Heatmap(days map[string]*Day, now time.Time) []DayPoint {
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	out := make([]DayPoint, 0, 364)
	for i := 363; i >= 0; i-- {
		d := today.AddDate(0, 0, -i)
		key := d.Format("2006-01-02")
		point := DayPoint{Day: key}
		if src, ok := days[key]; ok {
			point.Usage = src.Usage
			point.Requests = src.Requests
		}
		out = append(out, point)
	}
	return out
}

// Sessions 返回按用量排序的会话列表。
func (s *Store) Sessions(limit int) []*SessionEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*SessionEntry, 0, len(s.ledger.Sessions))
	for _, v := range s.ledger.Sessions {
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LastAt != out[j].LastAt {
			return out[i].LastAt > out[j].LastAt
		}
		return out[i].OutputTokens > out[j].OutputTokens
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Models 返回按用量排序的模型列表。
func (s *Store) Models() []*ModelEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ModelEntry, 0, len(s.ledger.Models))
	for _, v := range s.ledger.Models {
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].LastAt > out[j].LastAt
	})
	return out
}

// SessionUsage 返回单会话累计（不存在返回 nil）。
func (s *Store) SessionUsage(id string) *SessionEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ledger.Sessions[id]
}
