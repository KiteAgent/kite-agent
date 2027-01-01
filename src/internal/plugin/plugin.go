// Package plugin 实现外部工具插件：以**独立进程**形式运行的工具提供方。
//
// 协议用 MCP（Model Context Protocol）的 stdio 子集 —— JSON-RPC 2.0 over
// stdin/stdout，换行分隔。选它的理由：
//
//  1. 生态现成：写一个 MCP server 就能当插件，不用为本项目单独写适配
//  2. 语言无关：插件可以用任何语言写（Python/Node/Rust…）
//  3. 崩溃隔离：插件进程挂了不影响主进程
//  4. **主二进制不用重新编译**就能增加工具 —— 这是核心设计目标
//
// 支持的方法子集：initialize / notifications/initialized / tools/list / tools/call。
// 不实现 resources、prompts、sampling 等扩展（以后按需加）。
package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// RPCVersion 是 JSON-RPC 版本号。
const RPCVersion = "2.0"

// MCPProtocolVersion 是我们实现的 MCP 版本。
const MCPProtocolVersion = "2024-11-05"

// request 是发往插件的请求。
type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// response 是插件回包。
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError 是 JSON-RPC 错误。
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// ServerInfo 是插件自报的信息。
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// initResult 是 initialize 的结果。
type initResult struct {
	ProtocolVersion string     `json:"protocolVersion"`
	ServerInfo      ServerInfo `json:"serverInfo"`
}

// ToolDef 是插件声明的工具。
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// listResult 是 tools/list 的结果。
type listResult struct {
	Tools []ToolDef `json:"tools"`
}

// callResult 是 tools/call 的结果。
type callResult struct {
	Content []callContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// callContent 是单个内容块。
type callContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Process 是一个已启动的插件进程。
type Process struct {
	// Name 是配置的插件名（用于日志与区分）
	Name string
	// Command 是启动命令
	Command string
	// Info 是插件自报的信息
	Info ServerInfo
	// Tools 是插件提供的工具
	Tools []ToolDef

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	mu     sync.Mutex
	nextID int64
	// pending 按 id 挂起等待中的回包
	pending map[int64]chan response
	// readErr 是读循环退出的原因，用于诊断
	readErr error
	// closed 标记进程是否已退出
	closed bool
}

// Start 启动插件并完成 MCP 握手。
//
// timeout 是握手的超时；为 0 时用 15 秒。
func Start(ctx context.Context, name, command string, args []string, timeout time.Duration) (*Process, error) {
	if command == "" {
		return nil, fmt.Errorf("插件 %s：命令为空", name)
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	cmd := exec.Command(command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("插件 %s：创建 stdin 失败: %w", name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("插件 %s：创建 stdout 失败: %w", name, err)
	}
	// 插件的 stderr 透传到主进程 stderr，便于排查
	cmd.Stderr = stderrWriter(name)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("插件 %s：启动失败: %w", name, err)
	}

	p := &Process{
		Name:    name,
		Command: command,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReaderSize(stdout, 1<<20),
		pending: make(map[int64]chan response),
	}
	go p.readLoop()

	// 握手关键时刻：必须在 timeout 内完成
	handCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := p.initialize(handCtx); err != nil {
		p.Close()
		return nil, fmt.Errorf("插件 %s：握手失败: %w", name, err)
	}

	tools, err := p.ListTools(handCtx)
	if err != nil {
		p.Close()
		return nil, fmt.Errorf("插件 %s：列出工具失败: %w", name, err)
	}
	p.Tools = tools
	return p, nil
}

// initialize 完成 initialize + notifications/initialized。
func (p *Process) initialize(ctx context.Context) error {
	var res initResult
	if err := p.call(ctx, "initialize", map[string]any{
		"protocolVersion": MCPProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "kite-agent",
			"version": "dev",
		},
	}, &res); err != nil {
		return err
	}
	p.Info = res.ServerInfo
	// notifications/initialized 没有 id，插件不该回包
	if err := p.notify("notifications/initialized", map[string]any{}); err != nil {
		return err
	}
	return nil
}

// ListTools 拉取工具清单。
func (p *Process) ListTools(ctx context.Context) ([]ToolDef, error) {
	var res listResult
	if err := p.call(ctx, "tools/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	return res.Tools, nil
}

// CallTool 调用插件提供的一个工具。
func (p *Process) CallTool(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	// MCP 要求参数嵌在 arguments 里：{"name": "...", "arguments": {...}}
	// 曾把参数铺到顶层，插件读不到 arguments 就用了默认值（已踩）。
	var arguments any = map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &arguments); err != nil {
			return "", false, fmt.Errorf("参数不是合法 JSON: %w", err)
		}
	}
	params := map[string]any{"name": name, "arguments": arguments}

	var res callResult
	if err := p.call(ctx, "tools/call", params, &res); err != nil {
		return "", true, err
	}
	var parts []string
	for _, c := range res.Content {
		if c.Type == "text" || c.Type == "" {
			parts = append(parts, c.Text)
		} else {
			parts = append(parts, fmt.Sprintf("[%s 内容块暂不支持]", c.Type))
		}
	}
	return strings.Join(parts, "\n"), res.IsError, nil
}

// call 发送请求并等待回包。
func (p *Process) call(ctx context.Context, method string, params any, out any) error {
	id, ch, err := p.send(method, params)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return ctx.Err()
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("%s 返回错误 %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("%s 结果解析失败: %w", method, err)
			}
		}
		return nil
	}
}

// send 写入请求并登记等待通道。
func (p *Process) send(method string, params any) (int64, chan response, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, nil, fmt.Errorf("插件 %s 已退出", p.Name)
	}
	p.nextID++
	id := p.nextID
	ch := make(chan response, 1)
	p.pending[id] = ch
	stdin := p.stdin
	p.mu.Unlock()

	line, err := json.Marshal(request{JSONRPC: RPCVersion, ID: id, Method: method, Params: params})
	if err != nil {
		return 0, nil, err
	}
	if _, err := stdin.Write(append(line, '\n')); err != nil {
		return 0, nil, fmt.Errorf("写入插件 %s 失败: %w", p.Name, err)
	}
	return id, ch, nil
}

// notify 发送不带 id 的通知。
func (p *Process) notify(method string, params any) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return fmt.Errorf("插件 %s 已退出", p.Name)
	}
	stdin := p.stdin
	p.mu.Unlock()

	line, err := json.Marshal(request{JSONRPC: RPCVersion, Method: method, Params: params})
	if err != nil {
		return err
	}
	if _, err := stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("通知插件 %s 失败: %w", p.Name, err)
	}
	return nil
}

// readLoop 持续读插件输出并分发给等待者。
func (p *Process) readLoop() {
	for {
		line, err := p.stdout.ReadBytes('\n')
		if err != nil {
			p.failAll(fmt.Errorf("插件 %s 输出结束: %w", p.Name, err))
			return
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			continue
		}
		var resp response
		if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
			// 插件可能打印了非 JSON 的调试信息，忽略而不是崩掉
			continue
		}
		if resp.ID == 0 {
			continue // 通知，忽略
		}
		p.mu.Lock()
		ch, ok := p.pending[resp.ID]
		if ok {
			delete(p.pending, resp.ID)
		}
		p.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

// failAll 唤醒所有等待者并标记进程关闭。
func (p *Process) failAll(err error) {
	p.mu.Lock()
	p.closed = true
	p.readErr = err
	pending := p.pending
	p.pending = make(map[int64]chan response)
	p.mu.Unlock()

	for id, ch := range pending {
		select {
		case ch <- response{ID: id, Error: &rpcError{Code: -32000, Message: err.Error()}}:
		default:
		}
	}
}

// Close 关闭插件进程。
func (p *Process) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	stdin := p.stdin
	cmd := p.cmd
	p.mu.Unlock()

	if stdin != nil {
		stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		// 先给一次体面退出的机会
		done := make(chan struct{})
		go func() {
			cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			cmd.Process.Kill()
		}
	}
	return nil
}

// Err 返回读循环的错误原因（排查用）。
func (p *Process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readErr
}

// stderrWriter 把插件的 stderr 转发到主进程 stderr，并带上插件名前缀。
func stderrWriter(name string) io.Writer {
	return &prefixWriter{prefix: "[plugin:" + name + "] ", w: stderr()}
}
