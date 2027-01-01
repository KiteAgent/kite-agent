package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// TestHelperPlugin 是测试用的假插件。
//
// 用 re-exec 方式跑：设置 KITE_TEST_PLUGIN=1 时，测试进程自己扮演插件，
// 从 stdin 读 JSON-RPC 并从 stdout 回包。这样测试不依赖 python/node。
func TestHelperPlugin(t *testing.T) {
	if os.Getenv("KITE_TEST_PLUGIN") != "1" {
		return
	}
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := dec.Decode(&req); err != nil {
			return
		}
		if req.ID == 0 {
			continue // 通知
		}
		switch req.Method {
		case "initialize":
			enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"serverInfo":      map[string]string{"name": "fake", "version": "9.9"},
				},
			})
		case "tools/list":
			enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{
					{
						"name":        "ping",
						"description": "回显",
						"inputSchema": map[string]any{"type": "object"},
					},
				}},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			json.Unmarshal(req.Params, &p)
			enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]string{{"type": "text", "text": fmt.Sprintf("pong:%v", p.Arguments["msg"])}},
				},
			})
		}
	}
}

// helperSpec 返回启动测试插件的规格。
func helperSpec() Spec {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return Spec{
		Name:    "fake",
		Command: exe,
		Args:    []string{"-test.run=TestHelperPlugin", "--"},
	}
}

// TestPluginRoundTrip 校验完整链路：启动 → 握手 → 列工具 → 调用 → 关闭。
func TestPluginRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过进程级测试")
	}
	t.Setenv("KITE_TEST_PLUGIN", "1")

	reg := tool.NewRegistry()
	m := Load(context.Background(), []Spec{helperSpec()}, reg)
	defer m.Close()

	if len(m.Failures) > 0 {
		t.Fatalf("插件启动失败: %v", m.Failures)
	}
	if len(m.Procs()) != 1 {
		t.Fatalf("应有 1 个插件进程，实得 %d", len(m.Procs()))
	}
	p := m.Procs()[0]
	if p.Info.Name != "fake" {
		t.Fatalf("serverInfo 不对: %+v", p.Info)
	}
	if len(p.Tools) != 1 || p.Tools[0].Name != "ping" {
		t.Fatalf("工具清单不对: %+v", p.Tools)
	}

	// 工具应以「插件名.工具名」注册
	registered, ok := reg.Get("fake.ping")
	if !ok {
		t.Fatalf("应以带前缀的名字注册，现有：%v", reg.Names())
	}

	out, err := registered.Run(context.Background(), json.RawMessage(`{"msg":"hi"}`), &tool.Env{})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if out != "pong:hi" {
		t.Fatalf("参数未正确透传给插件（参数嵌在 arguments 里）：got %q", out)
	}
}

// TestPluginRiskDefaultsToExecute 校验插件工具默认按最高风险处理。
// 这是安全属性：外部插件是任意代码，不能被默认当成只读放行。
func TestPluginRiskDefaultsToExecute(t *testing.T) {
	if parseRisk("") != perm.RiskExecute {
		t.Fatal("空风险应默认 execute")
	}
	if parseRisk("nonsense") != perm.RiskExecute {
		t.Fatal("非法风险应默认 execute")
	}
	if parseRisk("read") != perm.RiskRead {
		t.Fatal("read 应解析为 RiskRead")
	}
	if parseRisk("write") != perm.RiskWrite {
		t.Fatal("write 应解析为 RiskWrite")
	}
}

// TestPluginFailureIsSoft 校验坏插件不阻断整体（fail soft）。
func TestPluginFailureIsSoft(t *testing.T) {
	reg := tool.NewRegistry()
	m := Load(context.Background(), []Spec{
		{Name: "missing", Command: "/nonexistent-binary-xyz"},
	}, reg)
	defer m.Close()

	if len(m.Failures) != 1 {
		t.Fatalf("应记录 1 个失败，实得 %d", len(m.Failures))
	}
	if len(m.Procs()) != 0 {
		t.Fatal("坏插件不应留下进程")
	}
	if len(reg.Names()) != 0 {
		t.Fatal("坏插件不应注册工具")
	}
}

// TestPluginEmptyCommandIsFailure 校验空命令被视为失败而不是 panic。
func TestPluginEmptyCommandIsFailure(t *testing.T) {
	reg := tool.NewRegistry()
	m := Load(context.Background(), []Spec{{Name: "empty"}}, reg)
	if len(m.Failures) != 1 {
		t.Fatalf("空命令应记为失败，实得 %d", len(m.Failures))
	}
}

// TestProcessCloseIdempotent 校验 Close 可重复调用。
func TestProcessCloseIdempotent(t *testing.T) {
	t.Setenv("KITE_TEST_PLUGIN", "1")
	p, err := Start(context.Background(), "fake", helperSpec().Command, helperSpec().Args, 10*time.Second)
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("首次关闭失败: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("重复关闭不应报错: %v", err)
	}
}
