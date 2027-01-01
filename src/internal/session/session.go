// Package session 提供 JSONL 会话持久化与恢复。
//
// 格式：首行是 meta（模型、工作目录、创建时间），之后每行一条消息。
// 追加写、整文件读——不做增量索引，会话规模在本机（数万条以内）完全够用。
package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"kite-agent/internal/llm"
)

// Meta 是会话元信息。
//
// 它是**追加式更新**的：每次元信息变化就往文件末尾再写一行 meta，
// 读取时后面覆盖前面。这样不需要重写整个文件（会话可能有几万行）。
type Meta struct {
	Version     int    `json:"version"`
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	TitleSource string `json:"titleSource,omitempty"`
	TitleSeq    int64  `json:"titleSeq,omitempty"`
	Model       string `json:"model"`
	// Provider 是该会话用的 provider 名。
	//
	// 只存 model 不够：不同 provider 可能提供同名模型（longcat / longcat2 都有
	// LongCat-2.6-Flash-Preview），密钥与端点不同，必须一起记住。
	Provider string `json:"provider,omitempty"`
	WorkDir  string `json:"workDir"`
	Turns    int    `json:"turns"`
	Archived bool   `json:"archived,omitempty"`
	// Pinned 表示置顶：列表里排在最前（对齐 DSH 的 workspace/pin-session）
	Pinned    bool      `json:"pinned,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	// LastCompactAt 是最近一次压缩的时间（零值表示从未压缩）
	LastCompactAt time.Time `json:"lastCompactAt,omitempty"`
	// ForkedFrom 是来源会话 id（非分支会话为空）
	ForkedFrom string `json:"forkedFrom,omitempty"`
	// ForkedFromMessage 是分叉点：来源会话的前 N 条消息被复制过来
	ForkedFromMessage int `json:"forkedFromMessage,omitempty"`

	// TurnEvents 记录每一轮 turn/start 与 turn/end 自己的事件序号。
	//
	// ★ 为什么必须单独存：DSH 的会话日志里 turn/start、user/message、
	// assistant/message、turn/end 各自有**独立且唯一**的 seq，App 的
	// reduceFrame 会按 seq 去重。我们原来回放时把 turn/start 复用用户消息的
	// seq、turn/end 复用助手消息的 seq，于是 App 把 turn/end 当成重复帧丢掉 ——
	// 表现为「点进已完成的对话会一直转圈」。
	TurnEvents []TurnEventSeq `json:"turnEvents,omitempty"`

	// LastSeq 是**已分配的最大事件序号**。
	//
	// ★ 消息与流事件必须共用这一套编号（对齐 DSH 的会话日志全局 seq）：
	// App 用流里收到的 seq 当下一轮轮询的 `afterSeq`，
	// 两套编号不一致会导致它永远拿不到新消息。
	LastSeq int64 `json:"lastSeq,omitempty"`

	// ── 用量累计（供移动端状态栏显示） ─────────────────────────────
	//
	// 必须落盘：App 重开一个旧会话时也要显示 tok/s 与上下文占用，
	// 只算内存的话一重启就归零。
	DecodeMs     int64 `json:"decodeMs,omitempty"`     // 解码耗时累计（毫秒）
	DecodeTokens int64 `json:"decodeTokens,omitempty"` // 解码 token 累计
	// TtftSteps 是首 token 延迟的累计次数（= 模型调用次数）。
	//
	// 少了它，ttftMs 就不知道该除以几，App 的首 token 平均延迟只能显示 0。
	TtftSteps int64 `json:"ttftSteps,omitempty"`
	TtftMs    int64 `json:"ttftMs,omitempty"` // 首 token 延迟累计
	LlmMs     int64 `json:"llmMs,omitempty"`  // 模型调用耗时累计
	ToolMs    int64 `json:"toolMs,omitempty"` // 工具执行耗时累计
	Steps     int64 `json:"steps,omitempty"`  // 模型回合数累计
}

// TurnEventSeq 是一轮里两个生命周期事件各自的序号。
type TurnEventSeq struct {
	Turn  int64 `json:"turn"`
	Start int64 `json:"start,omitempty"`
	End   int64 `json:"end,omitempty"`
	// StartedAt / EndedAt 是这一轮的起止时刻（毫秒）。
	//
	// 实测踩过：以前回复只写一个「会话最后更新时间」，于是每一轮的 endedAt 都相同，
	// App 算出来的用时是「5 分 44 秒」这种会话总时长，轮次看着像被并成了一段。
	StartedAt int64 `json:"startedAt,omitempty"`
	EndedAt   int64 `json:"endedAt,omitempty"`
	// EndReason 是 turn/end 的 reason.kind（completed / interrupted / error / max-tokens）。
	//
	// 历史接口要按它映射 App 认的 turnLifecycle.state：interrupted→aborted、
	// error→error、max-tokens→max-tokens，其余 completed（App 白名单见
	// lib/mobile/turn-lifecycle.js 的 turnEndState）。不存下来就只能一律写 completed。
	EndReason string `json:"endReason,omitempty"`
}

// SetTurnStartSeq 记录某一轮 turn/start 的序号与开始时刻（atMs 为 0 时取当前时间）。
func (s *Session) SetTurnStartSeq(turn, seq, atMs int64) error {
	if turn <= 0 || seq <= 0 {
		return nil
	}
	if atMs == 0 {
		atMs = time.Now().UnixMilli()
	}
	for i := range s.Meta.TurnEvents {
		if s.Meta.TurnEvents[i].Turn == turn {
			if s.Meta.TurnEvents[i].Start == seq && s.Meta.TurnEvents[i].StartedAt == atMs {
				return nil
			}
			s.Meta.TurnEvents[i].Start = seq
			s.Meta.TurnEvents[i].StartedAt = atMs
			return s.writeMeta()
		}
	}
	s.Meta.TurnEvents = append(s.Meta.TurnEvents, TurnEventSeq{Turn: turn, Start: seq, StartedAt: atMs})
	return s.writeMeta()
}

// SetTurnEndSeq 记录某一轮 turn/end 的序号与结束时刻（atMs 为 0 时取当前时间）。
func (s *Session) SetTurnEndSeq(turn, seq, atMs int64) error {
	return s.SetTurnEnd(turn, seq, atMs, "")
}

// SetTurnEnd 记录某一轮 turn/end 的序号、结束时刻与 reason.kind（atMs 为 0 时取当前时间）。
func (s *Session) SetTurnEnd(turn, seq, atMs int64, reason string) error {
	if turn <= 0 || seq <= 0 {
		return nil
	}
	if atMs == 0 {
		atMs = time.Now().UnixMilli()
	}
	for i := range s.Meta.TurnEvents {
		if s.Meta.TurnEvents[i].Turn == turn {
			if s.Meta.TurnEvents[i].End == seq && s.Meta.TurnEvents[i].EndedAt == atMs &&
				s.Meta.TurnEvents[i].EndReason == reason {
				return nil
			}
			s.Meta.TurnEvents[i].End = seq
			s.Meta.TurnEvents[i].EndedAt = atMs
			s.Meta.TurnEvents[i].EndReason = reason
			return s.writeMeta()
		}
	}
	s.Meta.TurnEvents = append(s.Meta.TurnEvents, TurnEventSeq{Turn: turn, End: seq, EndedAt: atMs, EndReason: reason})
	return s.writeMeta()
}

// TurnSeqOf 返回某一轮 turn/start 与 turn/end 的序号（0 表示没有记录）。
func (s *Session) TurnSeqOf(turn int64) (int64, int64) {
	for _, te := range s.Meta.TurnEvents {
		if te.Turn == turn {
			return te.Start, te.End
		}
	}
	return 0, 0
}

// line 是磁盘上的一行。
type line struct {
	Meta    *Meta          `json:"meta,omitempty"`
	Title   *titleRecord   `json:"titleEvent,omitempty"`
	Command *CommandRecord `json:"command,omitempty"`
	Message *llm.Message   `json:"message,omitempty"`
	Compact *CompactRecord `json:"compact,omitempty"`
	At      time.Time      `json:"at"`
}

// CommandRecord 一次追加完整的 run/done 身份及终态。不保存参数，不放进模型消息。
type CommandRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ResultKind string `json:"resultKind"`
	Text       string `json:"text"`
	RunSeq     int64  `json:"runSeq"`
	RunTime    int64  `json:"runTime"`
	Seq        int64  `json:"seq"`
	Time       int64  `json:"time"`
}

func (s *Session) AppendCommand(c CommandRecord) error {
	if c.ID == "" || c.RunSeq <= 0 || c.Seq <= c.RunSeq || (c.ResultKind != "success" && c.ResultKind != "error") {
		return fmt.Errorf("无效的命令记录")
	}
	if len(c.Text) > 1<<20 {
		return fmt.Errorf("命令结果过大")
	}
	if err := s.appendLine(line{Command: &c, At: time.UnixMilli(c.Time)}); err != nil {
		return err
	}
	s.Commands = append(s.Commands, c)
	s.SetLastSeqFloor(c.Seq)
	return nil
}

// 标题独立追加，不能用另一个已打开的会话实例写回整份旧 meta。
type titleRecord struct {
	Title  string `json:"title"`
	Source string `json:"source"`
	Seq    int64  `json:"seq"`
}

// CompactRecord 是压缩摘要的持久化记录。
//
// 写入时机：上下文压缩发生时。Cut 表示「前 Cut 条消息已被摘要取代」。
// 读取时按顺序应用：留 Messages[Cut:]，前面换成摘要——
// 这样重启后不需要重新压缩（原实现每次新回合都要重算一遍摘要）。
type CompactRecord struct {
	// Summary 是摘要正文
	Summary string `json:"summary"`
	// Cut 是被摘要取代的消息条数
	Cut int `json:"cut"`
	// TokensBefore / TokensAfter 便于观察压缩效果
	TokensBefore int `json:"tokensBefore"`
	TokensAfter  int `json:"tokensAfter"`
	// At 是压缩发生的时间
	At time.Time `json:"at"`
}

// Store 是会话存储。
type Store struct {
	dir string
}

// NewStore 构造存储，dir 为会话根目录（会被创建）。
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("session: 创建目录失败: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Dir 返回会话存储目录（备份/快照用）。
func (s *Store) Dir() string { return s.dir }

// Path 返回某个会话的文件路径。
func (s *Store) Path(id string) string {
	return filepath.Join(s.dir, id+".jsonl")
}

// List 返回会话 id（按文件修改时间倒序）。
func (s *Store) List() ([]string, error) {
	return s.ListWith(StoreListOptions{})
}

// ListWith 按选项返回会话 id。
func (s *Store) ListWith(opts StoreListOptions) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	type item struct {
		id     string
		mod    time.Time
		pinned bool
	}
	var items []item
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{
			id:  e.Name()[:len(e.Name())-len(".jsonl")],
			mod: info.ModTime(),
		})
	}
	// 简单插入排序，会话数量少
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].mod.After(items[j-1].mod); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
	// 置顶标记：读 meta 判断（与归档同一套逻辑）
	for i := range items {
		items[i].pinned = s.isPinned(items[i].id)
	}
	// 置顶优先，其余保持时间倒序（稳定排序）
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].pinned != items[j].pinned {
			return items[i].pinned
		}
		return false
	})
	out := make([]string, 0, len(items))
	for _, it := range items {
		// 归档状态只能通过 meta 判断，而 meta 行可能出现在文件末尾
		// （SetArchived 是追加写入），所以每次都要读。
		archived, err := s.isArchived(it.id)
		if err == nil {
			if opts.OnlyArchived && !archived {
				continue
			}
			// OnlyArchived 时不受 IncludeArchived 影响（两者语义不同）
			if !opts.OnlyArchived && !opts.IncludeArchived && archived {
				continue
			}
		}
		out = append(out, it.id)
	}
	return out, nil
}

// isArchived 快速判断会话是否已归档（只读 meta 行，不解整个会话）。
func (s *Store) isArchived(id string) (bool, error) {
	f, err := os.Open(s.Path(id))
	if err != nil {
		return false, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	archived := false
	for scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			continue
		}
		if l.Meta != nil {
			// meta 是追加式更新的：后面的覆盖前面的。
			// 归档标记可能写在文件末尾，所以必须扫完，不能提前停。
			archived = l.Meta.Archived
		}
	}
	return archived, scanner.Err()
}

// Session 是一个已打开的会话。
type Session struct {
	Meta     Meta
	Messages []llm.Message
	Commands []CommandRecord
	store    *Store
	file     *os.File
	// summaryPrefix 是 Messages 开头由压缩摘要占据的条数（0 或 1）。
	// 分叉时必须跳过它：摘要描述的是源会话的上下文，带到新分支会让模型
	// 误以为新会话前面还有未显示的内容。
	summaryPrefix int
}

// Create 新建会话并落盘 meta。
func (s *Store) Create(id, model, workDir string) (*Session, error) {
	path := s.Path(id)
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("session: 会话已存在: %s", id)
	}
	now := time.Now()
	sess := &Session{
		Meta: Meta{
			Version:   1,
			ID:        id,
			Model:     model,
			WorkDir:   workDir,
			CreatedAt: now,
			UpdatedAt: now,
		},
		store: s,
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	sess.file = f
	metaLine := line{Meta: &sess.Meta, At: now}
	b, err := json.Marshal(metaLine)
	if err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return nil, err
	}
	return sess, nil
}

// Open 打开已有会话并读回全部消息。
func (s *Store) Open(id string) (*Session, error) {
	f, err := os.Open(s.Path(id))
	if err != nil {
		return nil, fmt.Errorf("session: 打开失败: %w", err)
	}
	defer f.Close()

	sess := &Session{store: s}
	cmdIndex := map[string]int{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			continue // 跳过损坏行，不让一行坏掉整份会话
		}
		if l.Meta != nil {
			prior := sess.Meta
			sess.Meta = *l.Meta
			if prior.TitleSeq > sess.Meta.TitleSeq {
				sess.Meta.Title, sess.Meta.TitleSeq, sess.Meta.TitleSource = prior.Title, prior.TitleSeq, prior.TitleSource
				if prior.UpdatedAt.After(sess.Meta.UpdatedAt) {
					sess.Meta.UpdatedAt = prior.UpdatedAt
				}
			}
			continue
		}
		if c := l.Command; c != nil && c.ID != "" && c.Seq > c.RunSeq && c.RunSeq > 0 {
			if i, ok := cmdIndex[c.ID]; ok {
				if c.Seq > sess.Commands[i].Seq {
					sess.Commands[i] = *c
				}
			} else {
				cmdIndex[c.ID] = len(sess.Commands)
				sess.Commands = append(sess.Commands, *c)
			}
			continue
		}
		if e := l.Title; e != nil {
			if e.Seq > sess.Meta.TitleSeq {
				sess.Meta.Title, sess.Meta.TitleSource, sess.Meta.TitleSeq = e.Title, e.Source, e.Seq
				sess.Meta.UpdatedAt = l.At
			}
			continue
		}
		if l.Compact != nil {
			// 应用压缩记录：前 Cut 条已被摘要取代
			sess.applyCompact(*l.Compact)
			continue
		}
		if l.Message != nil {
			m := *l.Message
			// 老会话的 message 没有 timeMs 字段：用这一行的 At 回填，
			// 这样历史接口下发的 item.time 仍是真实时间（不是会话创建时间）。
			if m.TimeMs == 0 && !l.At.IsZero() {
				m.TimeMs = l.At.UnixMilli()
			}
			sess.Messages = append(sess.Messages, m)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if sess.Meta.ID == "" {
		return nil, fmt.Errorf("session: %s 不是合法会话文件（缺 meta）", id)
	}
	sess.SetLastSeqFloor(sess.Meta.TitleSeq)
	for _, c := range sess.Commands {
		sess.SetLastSeqFloor(c.Seq)
		if at := time.UnixMilli(c.Time); at.After(sess.Meta.UpdatedAt) {
			sess.Meta.UpdatedAt = at
		}
	}
	return sess, nil
}

// Append 追加一条消息并立即落盘。
// NextSeq 分配并返回下一个事件序号（持久化在 Meta.LastSeq）。
//
// 消息与实时事件都从这里取号，保证 `/session/messages` 的 `seq` 与
// `session/stream` 的 `seq` 是同一套 —— App 的 `afterSeq` 靠这个对齐。
func (s *Session) NextSeq() int64 {
	s.Meta.LastSeq++
	return s.Meta.LastSeq
}

// LastSeqOf 返回当前已分配的最大序号（不递增）。
func (s *Session) LastSeqOf() int64 { return s.Meta.LastSeq }

// SetLastSeqFloor 保证 LastSeq 至少是 n（加载老会话时补齐用）。
func (s *Session) SetLastSeqFloor(n int64) {
	if n > s.Meta.LastSeq {
		s.Meta.LastSeq = n
	}
}

func (s *Session) Append(m llm.Message) error {
	if s.file == nil {
		f, err := os.OpenFile(s.store.Path(s.Meta.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		s.file = f
	}
	// 分配全局序号：消息与实时事件共用这一套（见 llm.Message.Seq 注释）。
	if m.Seq == 0 {
		s.Meta.LastSeq++
		m.Seq = s.Meta.LastSeq
	} else if m.Seq > s.Meta.LastSeq {
		s.Meta.LastSeq = m.Seq
	}
	if m.TimeMs == 0 {
		m.TimeMs = time.Now().UnixMilli()
	}
	l := line{Message: &m, At: time.Now()}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if _, err := s.file.Write(append(b, '\n')); err != nil {
		return err
	}
	s.Messages = append(s.Messages, m)
	return nil
}

// Close 关闭底层文件。
func (s *Session) Close() error {
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// NewID 生成会话 id：时间戳-随机后缀，短且可排序。
func NewID() string {
	return fmt.Sprintf("%s-%04x", time.Now().Format("20060102-150405"), time.Now().UnixNano()&0xffff)
}

// SetTitleEvent 只追加标题，不影响已有消息、轮次和模型。
func (s *Session) SetTitleEvent(title, source string, seq int64) error {
	now := time.Now()
	if seq <= s.Meta.TitleSeq || strings.TrimSpace(title) == "" {
		return fmt.Errorf("无效或过期的标题")
	}
	if err := s.appendLine(line{Title: &titleRecord{Title: title, Source: source, Seq: seq}, At: now}); err != nil {
		return err
	}
	s.Meta.Title, s.Meta.TitleSource, s.Meta.TitleSeq, s.Meta.UpdatedAt = title, source, seq, now
	s.SetLastSeqFloor(seq)
	return nil
}

// SetTitle 更新会话标题（追加一行 meta）。
func (s *Session) SetTitle(title string) error {
	title = strings.TrimSpace(title)
	if title == s.Meta.Title {
		return nil
	}
	s.Meta.Title = title
	s.Meta.TitleSource = "user"
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// SetModel 更新会话模型（追加一行 meta）。
// SetProvider 记录该会话用的 provider 名。
func (s *Session) SetProvider(name string) error {
	if name == "" || name == s.Meta.Provider {
		return nil
	}
	s.Meta.Provider = name
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

func (s *Session) SetModel(model string) error {
	if model == "" || model == s.Meta.Model {
		return nil
	}
	s.Meta.Model = model
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// AddUsage 把一轮的耗时与 token 累计进 meta。
func (s *Session) AddUsage(decodeMs, decodeTokens, ttftMs, llmMs, toolMs int64, steps int) error {
	s.Meta.DecodeMs += decodeMs
	s.Meta.DecodeTokens += decodeTokens
	s.Meta.TtftMs += ttftMs
	s.Meta.LlmMs += llmMs
	s.Meta.ToolMs += toolMs
	s.Meta.Steps += int64(steps)
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// SetTurns 更新会话轮数（追加一行 meta）。
func (s *Session) SetTurns(n int) error {
	if n == s.Meta.Turns {
		return nil
	}
	s.Meta.Turns = n
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// writeMeta 把当前 Meta 作为一行追加到会话文件末尾。
// WriteMeta 落盘当前 meta（导出给需要「分配序号后立刻持久化」的调用方）。
func (s *Session) WriteMeta() error { return s.writeMeta() }

func (s *Session) writeMeta() error {
	if s.file == nil {
		f, err := os.OpenFile(s.store.Path(s.Meta.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		s.file = f
	}
	b, err := json.Marshal(line{Meta: &s.Meta, At: time.Now()})
	if err != nil {
		return err
	}
	_, err = s.file.Write(append(b, '\n'))
	return err
}

// Delete 删除会话文件（不可恢复）。
func (s *Store) Delete(id string) error {
	path := s.Path(id)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("session: 会话不存在: %s", id)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("session: 删除失败: %w", err)
	}
	return nil
}

// DeleteMany 批量删除，返回成功删除的 id 列表。
// 不存在的 id 会被跳过，不中断整批。
func (s *Store) DeleteMany(ids []string) ([]string, error) {
	var deleted []string
	var errs []string
	for _, id := range ids {
		if err := s.Delete(id); err != nil {
			errs = append(errs, id)
			continue
		}
		deleted = append(deleted, id)
	}
	if len(errs) > 0 {
		return deleted, fmt.Errorf("以下会话删除失败: %s", strings.Join(errs, ", "))
	}
	return deleted, nil
}

// Size 返回会话文件字节数。
func (s *Store) Size(id string) (int64, error) {
	info, err := os.Stat(s.Path(id))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// applyCompact 把压缩记录应用到已读入的消息上。
func (s *Session) applyCompact(rec CompactRecord) {
	if rec.Summary == "" {
		return
	}
	cut := rec.Cut
	if cut < 0 {
		cut = 0
	}
	if cut > len(s.Messages) {
		cut = len(s.Messages)
	}
	rest := make([]llm.Message, len(s.Messages)-cut)
	copy(rest, s.Messages[cut:])

	summary := llm.Message{
		Role: llm.RoleUser,
		Content: "[以下是前序对话的压缩摘要，原始细节已省略，需要时可重新查看文件]\n\n" +
			rec.Summary,
		TimeMs: rec.At.UnixMilli(),
	}
	s.Messages = append([]llm.Message{summary}, rest...)
	s.summaryPrefix = 1
	s.Meta.LastCompactAt = rec.At
}

// WriteCompact 把压缩结果落盘。
//
// cut 是"前 cut 条消息已被摘要取代"。写入后本进程内的 Messages 也会同步替换，
// 这样同一次运行里后续回合不会重复压缩。
func (s *Session) WriteCompact(rec CompactRecord) error {
	rec.At = time.Now()
	if rec.Summary == "" {
		return nil
	}
	if err := s.appendLine(line{Compact: &rec, At: rec.At}); err != nil {
		return err
	}
	s.applyCompact(rec)
	return nil
}

// LastCompacted 返回最近一次压缩的时间（零值表示从未压缩）。
func (s *Session) LastCompacted() time.Time { return s.Meta.LastCompactAt }

// SetArchived 归档 / 取消归档。归档的会话默认不出现在列表里，但不删除。
func (s *Session) SetArchived(v bool) error {
	if s.Meta.Archived == v {
		return nil
	}
	s.Meta.Archived = v
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// appendLine 追加一行并落盘。
func (s *Session) appendLine(l line) error {
	if s.file == nil {
		f, err := os.OpenFile(s.store.Path(s.Meta.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		s.file = f
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	_, err = s.file.Write(append(b, '\n'))
	return err
}

// SearchResult 是一条搜索结果。
type SearchResult struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Archived bool   `json:"archived"`
	// Snippet 是命中处的上下文片段
	Snippet string `json:"snippet"`
	// Field 是命中位置：title / message
	Field string `json:"field"`
	// UpdatedAt 用于排序
	UpdatedAt time.Time `json:"updatedAt"`
}

// SearchOptions 控制搜索范围。
type SearchOptions struct {
	// IncludeArchived 是否搜索已归档会话
	IncludeArchived bool
	// Limit 是最多返回多少条（0 表示 20）
	Limit int
	// CaseSensitive 区分大小写
	CaseSensitive bool
}

// Search 在会话标题与消息内容里检索关键词。
//
// 实现是线性扫描 JSONL：会话数量在本机（数百个以内）完全够用，
// 不引入 SQLite 索引（DSH 用的是 session-search-sqlite）。
// 若将来会话数过千，再考虑建索引。
func (s *Store) Search(query string, opts SearchOptions) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("搜索词不能为空")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	needle := query
	if !opts.CaseSensitive {
		needle = strings.ToLower(query)
	}

	ids, err := s.ListWith(StoreListOptions{IncludeArchived: true})
	if err != nil {
		return nil, err
	}

	var out []SearchResult
	for _, id := range ids {
		if len(out) >= limit {
			break
		}
		sess, err := s.Open(id)
		if err != nil {
			continue
		}
		if sess.Meta.Archived && !opts.IncludeArchived {
			continue
		}
		// 标题命中
		if match(sess.Meta.Title, needle, opts.CaseSensitive) {
			out = append(out, SearchResult{
				ID: id, Title: sess.Meta.Title, Archived: sess.Meta.Archived,
				Snippet: "标题：" + sess.Meta.Title, Field: "title",
				UpdatedAt: sess.Meta.UpdatedAt,
			})
			continue
		}
		// 消息命中
		for _, m := range sess.Messages {
			if match(m.Content, needle, opts.CaseSensitive) {
				out = append(out, SearchResult{
					ID: id, Title: sess.Meta.Title, Archived: sess.Meta.Archived,
					Snippet: snippet(m.Content, query, 80), Field: "message",
					UpdatedAt: sess.Meta.UpdatedAt,
				})
				break // 每个会话只报一次
			}
		}
	}
	return out, nil
}

// match 判断文本是否包含 needle。
func match(text, needle string, caseSensitive bool) bool {
	if text == "" {
		return false
	}
	if caseSensitive {
		return strings.Contains(text, needle)
	}
	return strings.Contains(strings.ToLower(text), needle)
}

// snippet 取命中位置附近的文本片段。
func snippet(text, query string, radius int) string {
	text = strings.ReplaceAll(text, "\n", " ")
	idx := strings.Index(strings.ToLower(text), strings.ToLower(query))
	if idx < 0 {
		if len([]rune(text)) <= radius*2 {
			return text
		}
		return string([]rune(text)[:radius*2]) + "…"
	}
	runes := []rune(text)
	// 把字节索引换算成 rune 索引
	byteToRune := len([]rune(text[:idx]))
	start := byteToRune - radius
	if start < 0 {
		start = 0
	}
	end := byteToRune + len([]rune(query)) + radius
	if end > len(runes) {
		end = len(runes)
	}
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out = out + "…"
	}
	return out
}

// StoreListOptions 控制会话列表。
type StoreListOptions struct {
	// IncludeArchived 是否包含已归档的会话
	IncludeArchived bool
	// OnlyArchived 只返回已归档的
	OnlyArchived bool
}

// Fork 从已有会话分叉出一个新会话。
//
// 语义（对齐 DSH 的 session/fork）：
//   - 复制来源会话的前 upTo 条消息到新会话，之后两条会话互不影响
//   - 新会话的 meta 记录 forkedFrom / forkedFromMessage，便于追溯
//   - 压缩摘要**不复制**：分叉点之后的历史是干净的，
//     带着旧摘要反而会让新会话误以为前面有未显示的内容
//
// upTo <= 0 表示复制全部消息。
func (s *Store) Fork(fromID string, upTo int, newID string) (*Session, error) {
	src, err := s.Open(fromID)
	if err != nil {
		return nil, fmt.Errorf("session: 分叉失败: %w", err)
	}
	defer src.Close()

	if newID == "" {
		newID = NewID()
	}
	dst, err := s.Create(newID, src.Meta.Model, src.Meta.WorkDir)
	if err != nil {
		return nil, err
	}

	// 跳过压缩摘要：分叉应该是干净的新分支
	start := src.summaryPrefix
	body := src.Messages[start:]
	total := len(body)
	if upTo <= 0 || upTo > total {
		upTo = total
	}
	for i := 0; i < upTo; i++ {
		if err := dst.Append(body[i]); err != nil {
			dst.Close()
			return nil, err
		}
	}

	// 记血缘
	dst.Meta.ForkedFrom = fromID
	dst.Meta.ForkedFromMessage = upTo
	dst.Meta.UpdatedAt = time.Now()
	if err := dst.writeMeta(); err != nil {
		dst.Close()
		return nil, err
	}
	return dst, nil
}

// Lineage 返回会话的血缘描述（用于显示）。
func (m Meta) Lineage() string {
	if m.ForkedFrom == "" {
		return ""
	}
	return fmt.Sprintf("← 分叉自 %s（第 %d 条消息之后）", m.ForkedFrom, m.ForkedFromMessage)
}

// SetPinned 置顶 / 取消置顶。置顶的会话在列表里排在最前。
func (s *Session) SetPinned(v bool) error {
	if s.Meta.Pinned == v {
		return nil
	}
	s.Meta.Pinned = v
	s.Meta.UpdatedAt = time.Now()
	return s.writeMeta()
}

// isPinned 判断会话是否置顶（读 meta）。
func (s *Store) isPinned(id string) bool {
	f, err := os.Open(s.Path(id))
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	pinned := false
	for scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			continue
		}
		if l.Meta != nil {
			pinned = l.Meta.Pinned
		}
	}
	return pinned
}
