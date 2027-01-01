// Package config 负责加载配置。
//
// 优先级：环境变量 > 配置文件 > 内置默认值。
// 配置文件是项目内的 JSON（默认 config/config.json），不落系统路径。
//
// 支持多 provider：配置里定义若干 provider，运行时用 -model / /model 切换。
// 密钥一律走环境变量，不落盘。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultBaseURL 是 LongCat 的 OpenAI 兼容端点。
const DefaultBaseURL = "https://api.longcat.com/openai/v1"

// DefaultModel 是默认模型。
const DefaultModel = "LongCat-2.6-Flash-Preview"

// DefaultContextWindow 是 LongCat 的上下文窗口（1M token）。
const DefaultContextWindow = 1048576

// Provider 是一个模型服务商。
type Provider struct {
	// Name 是配置里的标识（如 longcat）
	Name string `json:"name"`
	// BaseURL 是 OpenAI 兼容端点
	BaseURL string `json:"baseUrl"`
	// APIKeyEnv 是存放密钥的环境变量名
	APIKeyEnv string `json:"apiKeyEnv"`
	// Model 是该 provider 的默认模型
	Model string `json:"model"`
	// Models 是该 provider 的全部可选模型。
	//
	// 为空时退回 [Model]。多个 provider 共用同一个模型 id 是允许的
	// （例如 longcat / longcat2 都提供 LongCat-2.6-Flash-Preview，只是密钥不同）。
	Models []string `json:"models,omitempty"`
	// ContextWindow 是上下文窗口大小（token）。0 表示未知，预算显示会退化为"仅显示已用"。
	ContextWindow int `json:"contextWindow"`
	// ReasoningEffort 是推理强度（low / medium / high），空串表示不指定。
	//
	// 对齐 DSH 的 `reasoningEffort` 模型级配置：显式要求模型思考，
	// 否则对闲聊、一眼就会的问题会直接给答案（reasoning_content 为空），
	// 手机上就表现为「这条没有思考过程」。
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// ModelIDs 返回该 provider 的全部可选模型 id（去空、保序）。
func (p Provider) ModelIDs() []string {
	if len(p.Models) > 0 {
		out := make([]string, 0, len(p.Models))
		for _, id := range p.Models {
			if id != "" {
				out = append(out, id)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if p.Model != "" {
		return []string{p.Model}
	}
	return nil
}

// Config 是运行配置。
type Config struct {
	// Providers 是全部可用 provider（按 name 索引）
	Providers map[string]Provider `json:"providers"`
	// Active 是当前 provider 名
	Active string `json:"active"`
	// Model 是当前模型 id
	Model string `json:"model"`
	// BaseURL 是当前 provider 的端点
	BaseURL string `json:"baseUrl"`
	// APIKey 是当前 provider 的密钥（从环境变量读，不落盘）
	APIKey string `json:"-"`
	// WorkDir 是工具工作目录
	WorkDir string `json:"workDir"`
	// SessionDir 是会话存储目录
	SessionDir string `json:"sessionDir"`
	// MaxSteps 是单轮最大模型回合数
	MaxSteps int `json:"maxSteps"`
	// MaxOutput 是单次工具输出上限（字节）
	MaxOutput int `json:"maxOutput"`
	// CompactionThreshold 是触发上下文压缩的 token 阈值
	CompactionThreshold int `json:"compactionThreshold"`
	// CompactionKeepLast 是压缩后保留的最近消息数
	CompactionKeepLast int `json:"compactionKeepLast"`
	// Permission 是默认权限档位
	Permission string `json:"permission"`
	// MaxSubagentDepth 是子代理最大深度
	MaxSubagentDepth int `json:"maxSubagentDepth"`
	// SystemPromptFile 是可选的系统提示文件路径
	SystemPromptFile string `json:"systemPromptFile"`
	// Plugins 是外部工具插件的启动声明
	Plugins []pluginSpec `json:"plugins"`
}

// pluginSpec 是配置里的插件项。定义成 struct 而不是复用 plugin.Spec，
// 是为了不让 config 依赖 plugin（config 应该是零依赖的）。
type pluginSpec struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Risk    string   `json:"risk"`
}

// fileFormat 是磁盘上的配置形状。
type fileFormat struct {
	Providers           map[string]Provider `json:"providers"`
	Active              string              `json:"active"`
	Model               string              `json:"model"`
	WorkDir             string              `json:"workDir"`
	SessionDir          string              `json:"sessionDir"`
	MaxSteps            int                 `json:"maxSteps"`
	MaxOutput           int                 `json:"maxOutput"`
	CompactionThreshold int                 `json:"compactionThreshold"`
	CompactionKeepLast  int                 `json:"compactionKeepLast"`
	Permission          string              `json:"permission"`
	MaxSubagentDepth    int                 `json:"maxSubagentDepth"`
	SystemPromptFile    string              `json:"systemPromptFile"`
	Plugins             []pluginSpec        `json:"plugins"`
}

// DefaultProviders 返回内置的 provider 集合。
func DefaultProviders() map[string]Provider {
	return map[string]Provider{
		"longcat": {
			Name:          "longcat",
			BaseURL:       DefaultBaseURL,
			APIKeyEnv:     "LONGCAT_API_KEY",
			Model:         DefaultModel,
			ContextWindow: DefaultContextWindow,
		},
	}
}

// Load 读取配置文件并应用环境变量覆盖。
// path 为空时使用默认位置 <projectDir>/config/config.json
// （兼容旧布局 <projectDir>/data/config.json）。
func Load(path, projectDir string) (*Config, error) {
	cfg := &Config{
		Providers:           DefaultProviders(),
		Active:              "longcat",
		WorkDir:             projectDir,
		SessionDir:          filepath.Join(projectDir, "data", "sessions"),
		MaxSteps:            50,
		MaxOutput:           128 * 1024,
		CompactionThreshold: 60000,
		CompactionKeepLast:  12,
		Permission:          "workspace",
		MaxSubagentDepth:    2,
	}

	if path == "" {
		// 配置与运行时数据分开：config/ 放配置，data/ 放会话等运行期产物。
		// 优先读 config/config.json；找不到时回退到旧的 data/config.json，
		// 这样已有的部署不用手工搬文件也能继续跑。
		primary := filepath.Join(projectDir, "config", "config.json")
		legacy := filepath.Join(projectDir, "data", "config.json")
		if _, err := os.Stat(primary); err == nil {
			path = primary
		} else if _, err := os.Stat(legacy); err == nil {
			path = legacy
		} else {
			path = primary
		}
	}
	if raw, err := os.ReadFile(path); err == nil {
		var f fileFormat
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("config: 解析 %s 失败: %w", path, err)
		}
		if len(f.Providers) > 0 {
			cfg.Providers = f.Providers
		}
		if f.Active != "" {
			cfg.Active = f.Active
		}
		if f.Model != "" {
			cfg.Model = f.Model
		}
		if f.WorkDir != "" {
			cfg.WorkDir = f.WorkDir
		}
		if f.SessionDir != "" {
			cfg.SessionDir = f.SessionDir
		}
		if f.MaxSteps > 0 {
			cfg.MaxSteps = f.MaxSteps
		}
		if f.MaxOutput > 0 {
			cfg.MaxOutput = f.MaxOutput
		}
		if f.CompactionThreshold > 0 {
			cfg.CompactionThreshold = f.CompactionThreshold
		}
		if f.CompactionKeepLast > 0 {
			cfg.CompactionKeepLast = f.CompactionKeepLast
		}
		if f.Permission != "" {
			cfg.Permission = f.Permission
		}
		if f.MaxSubagentDepth > 0 {
			cfg.MaxSubagentDepth = f.MaxSubagentDepth
		}
		cfg.SystemPromptFile = f.SystemPromptFile
		cfg.Plugins = f.Plugins
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("config: 读取 %s 失败: %w", path, err)
	}

	// 环境变量覆盖 provider 名与模型
	if v := os.Getenv("KITE_PROVIDER"); v != "" {
		cfg.Active = v
	}
	if v := os.Getenv("KITE_MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("KITE_BASE_URL"); v != "" {
		// 自定义端点时视为单 provider
		cfg.Providers["__env"] = Provider{
			Name:          "__env",
			BaseURL:       v,
			APIKeyEnv:     "LONGCAT_API_KEY",
			Model:         cfg.Model,
			ContextWindow: DefaultContextWindow,
		}
		cfg.Active = "__env"
	}
	if v := os.Getenv("KITE_WORKDIR"); v != "" {
		cfg.WorkDir = v
	}

	if err := cfg.resolve(); err != nil {
		return nil, err
	}
	if cfg.WorkDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		cfg.WorkDir = wd
	}
	return cfg, nil
}

// resolve 根据 Active 解析出当前的 BaseURL / APIKey / Model。
func (c *Config) resolve() error {
	p, ok := c.Providers[c.Active]
	if !ok {
		names := c.ProviderNames()
		return fmt.Errorf("config: provider %q 未定义（可用：%s）", c.Active, strings.Join(names, ", "))
	}
	if c.Model == "" {
		c.Model = p.Model
	}
	c.BaseURL = p.BaseURL
	if p.APIKeyEnv == "" {
		return fmt.Errorf("config: provider %q 未指定 apiKeyEnv", c.Active)
	}
	// 这里只读取，不校验是否为空：
	// 列会话、删除会话这些管理命令不需要密钥，若在此处强校验会让它们无法使用（已踩）。
	c.APIKey = os.Getenv(p.APIKeyEnv)
	return nil
}

// CheckReady 校验当前 provider 是否具备发起请求的条件。
// 只在真正要跑对话时调用（turn / repl），管理命令不要调。
func (c *Config) CheckReady() error {
	if c.APIKey == "" {
		p := c.Providers[c.Active]
		return fmt.Errorf("provider %q 需要环境变量 %s，但未设置", c.Active, p.APIKeyEnv)
	}
	if c.BaseURL == "" {
		return fmt.Errorf("provider %q 未配置 baseUrl", c.Active)
	}
	return nil
}

// ContextWindow 返回当前 provider 的上下文窗口。
//
// provider 未声明时回落到 DefaultContextWindow：本项目支持的 provider 都是
// LongCat 一类的兼容端点，用同一个窗口估算。这会让预算百分比有参考价值，
// 但若要精确，请在配置里为每个 provider 写 contextWindow。
func (c *Config) ContextWindow() int {
	if p, ok := c.Providers[c.Active]; ok && p.ContextWindow > 0 {
		return p.ContextWindow
	}
	return DefaultContextWindow
}

// ProviderNames 返回全部 provider 名（排序后）。
func (c *Config) ProviderNames() []string {
	names := make([]string, 0, len(c.Providers))
	for n := range c.Providers {
		if strings.HasPrefix(n, "__") {
			continue // 隐藏环境变量构造的
		}
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// UseProvider 切换到指定 provider。
func (c *Config) UseProvider(name string) error {
	if _, ok := c.Providers[name]; !ok {
		return fmt.Errorf("provider %q 未定义（可用：%s）", name, strings.Join(c.ProviderNames(), ", "))
	}
	c.Active = name
	c.Model = ""
	return c.resolve()
}

// UseModel 切换当前模型（不改变 provider）。
func (c *Config) UseModel(model string) error {
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("模型 id 不能为空")
	}
	c.Model = model
	return nil
}

// Models 返回当前 provider 的可用模型（本实现没有模型目录接口，
// 只返回当前模型与配置里声明过的名字）。
func (c *Config) Models() []string {
	if p, ok := c.Providers[c.Active]; ok && p.Model != "" {
		if c.Model != "" && c.Model != p.Model {
			return []string{p.Model, c.Model}
		}
		return []string{p.Model}
	}
	return []string{c.Model}
}

// LoadSystemPrompt 读取自定义系统提示文件；未配置时返回空串。
func (c *Config) LoadSystemPrompt() (string, error) {
	if c.SystemPromptFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(c.SystemPromptFile)
	if err != nil {
		return "", fmt.Errorf("config: 读取系统提示失败: %w", err)
	}
	return string(raw), nil
}
