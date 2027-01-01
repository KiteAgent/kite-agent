package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BootstrapResult 描述启动时的配置状态，供终端首次引导与缺密钥警告使用。
type BootstrapResult struct {
	Created       bool
	Path          string
	Active        string
	Model         string
	APIKeyEnv     string
	APIKeyMissing bool
}

// Bootstrap 在首次启动时创建 config/config.json 模板，并加载最终配置。
// 已存在 config/config.json 或旧布局 data/config.json 时绝不重写；不存在时创建前者。
func Bootstrap(path, projectDir string) (*Config, BootstrapResult, error) {
	if projectDir == "" {
		projectDir = "."
	}
	target := path
	if target == "" {
		primary := filepath.Join(projectDir, "config", "config.json")
		legacy := filepath.Join(projectDir, "data", "config.json")
		if _, err := os.Stat(primary); err == nil {
			target = primary
		} else if _, err := os.Stat(legacy); err == nil {
			target = legacy
		} else {
			target = primary
		}
	}
	created := false
	if _, err := os.Stat(target); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, BootstrapResult{}, fmt.Errorf("config: 创建配置目录失败: %w", err)
		}
		if err := os.WriteFile(target, []byte(defaultConfigTemplate(projectDir)), 0o600); err != nil {
			return nil, BootstrapResult{}, fmt.Errorf("config: 写入首次配置模板失败: %w", err)
		}
		created = true
	}
	cfg, err := Load(path, projectDir)
	if err != nil {
		return nil, BootstrapResult{}, err
	}
	p := cfg.Providers[cfg.Active]
	result := BootstrapResult{
		Created:       created,
		Path:          target,
		Active:        cfg.Active,
		Model:         cfg.Model,
		APIKeyEnv:     p.APIKeyEnv,
		APIKeyMissing: cfg.APIKey == "",
	}
	return cfg, result, nil
}

func defaultConfigTemplate(projectDir string) string {
	return fmt.Sprintf(`{
  "_comment": "kite-agent 配置文件模板。JSON 不支持注释，字段说明放在 _comment_* 键中，程序会忽略它们。安全红线：只写环境变量名，绝不写密钥明文。",
  "_comment_providers": "providers：模型服务商集合，键是自定义名字。运行时可用 -provider / /provider 切换。",
  "providers": {
    "openai": {
      "_comment": "单个 provider。baseUrl 必须是 OpenAI 兼容端点。",
      "name": "openai",
      "_comment_baseUrl": "baseUrl：OpenAI 兼容 API 端点，程序在它后面拼 /chat/completions。请替换成你服务商的真实地址。",
      "baseUrl": "https://api.openai.com/v1",
      "_comment_apiKeyEnv": "apiKeyEnv：只写环境变量名，程序启动时从环境读取密钥，绝不落盘。这里使用默认变量名，请换成你自己的变量名。",
      "apiKeyEnv": "OPENAI_API_KEY",
      "_comment_model": "model：该 provider 的默认模型 id，必须是上方端点上真实存在的模型。",
      "model": "gpt-4o-mini",
      "_comment_models": "models：可选，该 provider 的全部可选模型 id 列表（供 /model 切换）。留空则退化为 [model]。",
      "models": ["gpt-4o-mini"],
      "_comment_contextWindow": "contextWindow：可选，上下文窗口 token 数；0 表示未知（按内置默认值估算）。",
      "contextWindow": 128000,
      "_comment_reasoningEffort": "reasoningEffort：可选，推理强度 low / medium / high；留空表示不指定。",
      "reasoningEffort": "medium"
    }
  },
  "_comment_active": "active：启动时使用的 provider 名，必须是 providers 中已有的键。",
  "active": "openai",
  "_comment_model": "model：启动时使用的模型 id，须属于 active 对应的 provider。",
  "model": "gpt-4o-mini",
  "_comment_workDir": "workDir：工具（read/write/edit/glob/grep/list）的工作目录，也是路径逃逸防护的边界。",
  "workDir": %q,
  "_comment_sessionDir": "sessionDir：会话 JSONL 落盘目录，建议保持在项目数据目录内。",
  "sessionDir": %q,
  "_comment_maxSteps": "maxSteps：单轮对话里模型最多被调用的回合数（含工具调用轮）。",
  "maxSteps": 50,
  "_comment_maxOutput": "maxOutput：单次工具输出返回给模型的最大字节数，超出会截断。",
  "maxOutput": 131072,
  "_comment_compactionThreshold": "compactionThreshold：上下文 token 达到该阈值时自动摘要压缩。",
  "compactionThreshold": 60000,
  "_comment_compactionKeepLast": "compactionKeepLast：压缩后保留的最近消息条数。",
  "compactionKeepLast": 12,
  "_comment_permission": "permission：默认权限档位 view / workspace / full。",
  "permission": "workspace",
  "_comment_maxSubagentDepth": "maxSubagentDepth：task 工具派生子代理的最大嵌套深度。",
  "maxSubagentDepth": 2,
  "_comment_systemPromptFile": "systemPromptFile：可选，自定义系统提示文件路径；留空用内置提示。",
  "systemPromptFile": "",
  "_comment_plugins": "plugins：外部工具插件（MCP stdio 协议）声明；不需要时保持空数组。",
  "plugins": []
}
`, projectDir, filepath.Join(projectDir, "data", "sessions"))
}

// FirstRunGuide 返回首次启动的终端引导文本。
func FirstRunGuide(r BootstrapResult) string {
	var b strings.Builder
	b.WriteString("=== kite-agent 首次启动引导 ===\n")
	fmt.Fprintf(&b, "已创建配置文件: %s\n", r.Path)
	b.WriteString("请打开该文件，按需填写 providers[*].baseUrl、apiKeyEnv、model 等字段。\n")
	fmt.Fprintf(&b, "当前 provider: %s\n", r.Active)
	if r.Model != "" {
		fmt.Fprintf(&b, "当前模型: %s\n", r.Model)
	}
	if r.APIKeyEnv != "" {
		fmt.Fprintf(&b, "API Key 环境变量名: %s\n", r.APIKeyEnv)
	}
	if r.APIKeyMissing {
		fmt.Fprintf(&b, "警告: 尚未设置 %s，当前无法调用模型。\n", r.APIKeyEnv)
	} else {
		b.WriteString("API Key 已设置，可以开始对话。\n")
	}
	b.WriteString("设置示例（替换为你的实际密钥）:\n")
	fmt.Fprintf(&b, "  export %s='你的密钥'\n", r.APIKeyEnv)
	b.WriteString("修改配置或密钥后，重启服务或进程生效：\n")
	b.WriteString("  systemctl restart kite-agent.service\n")
	b.WriteString("未配置 API Key 时，服务仍可启动；配对、会话管理等不依赖模型的功能可用。\n")
	return b.String()
}

// MissingKeyWarning 返回已有配置但缺 API Key 时的醒目警告。
func MissingKeyWarning(r BootstrapResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[警告] kite-agent 当前 provider %q 缺少环境变量 %s，当前无法调用模型。\n", r.Active, r.APIKeyEnv)
	fmt.Fprintf(&b, "设置示例：export %s='你的密钥'\n", r.APIKeyEnv)
	b.WriteString("修改后重启服务或进程生效：systemctl restart kite-agent.service\n")
	b.WriteString("未配置 API Key 时，服务仍可启动；配对、会话管理等不依赖模型的功能可用。\n")
	return b.String()
}
