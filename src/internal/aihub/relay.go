package aihub

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// RelayConfig 是面板可写的连接配置（对齐 /api/relay/config 收的字段）。
type RelayConfig struct {
	// RelayURL 是中转地址（空表示直连）
	RelayURL string `json:"relayUrl"`
	// LANEnabled 表示是否允许局域网直连
	LANEnabled bool `json:"lanEnabled"`
	// LANPort 是局域网直连端口
	LANPort int `json:"lanPort"`
	// Name 是设备名
	Name string `json:"name"`
	// PairingPolicy 是配对策略（allow / deny）
	PairingPolicy string `json:"pairingPolicy"`
	// UpdatedAt 是最后修改时间
	UpdatedAt int64 `json:"updatedAt"`
}

// RelayConfig 返回当前配置。
func (s *Server) RelayConfig() RelayConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.relayCfg
}

// SetRelayConfig 整体替换配置。
func (s *Server) SetRelayConfig(c RelayConfig) {
	c.UpdatedAt = time.Now().UnixMilli()
	s.mu.Lock()
	s.relayCfg = c
	s.pairingPolicy = c.PairingPolicy
	s.mu.Unlock()
}

// RegisterRelayRoutes 注册面板依赖的 /api/relay/* 接口。
//
// 设计说明：
//   - 这些接口**只做本机管理**（DSH 里它们是 localOnly），不接受远程调用
//   - 与移动 API 不同，它们**不需要设备凭据**（面板是坐在机器前的人打开的）
//   - 我们只提供 kite-agent 真实拥有的能力；隧道/FRP/云服务商那部分
//     回 structured 的空状态，让面板降级显示而不是报错
func (s *Server) RegisterRelayRoutes() {
	get := func(path string, h HandlerFunc) { s.Routes[path] = h }
	post := get // 我们不区分方法，统一在 handler 内判断

	// ── 核心状态与配对 ──
	get("/api/relay/status", s.relayStatus)
	get("/api/relay/pairing", s.relayPairing)
	get("/api/relay/pairing-check", s.relayPairingCheck)
	post("/api/relay/regenerate", s.relayRegenerate)
	post("/api/relay/toggle", s.relayToggle)
	post("/api/relay/config", s.relayConfigSet)
	get("/api/relay/devices", s.relayDevices)
	post("/api/relay/devices/revoke", s.relayRevokeDevice)
	get("/api/relay/addresses", s.relayAddresses)
	get("/api/relay/loopback", s.relayLoopback)
	get("/api/relay/onboarded", s.relayOnboarded)

	// ── 流量与自检（只给基础形状） ──
	// traffic：形状对齐 DSH 的 {...traffic.snapshot(), samples: series()}。
	// snapshot = {since, sentBytes, receivedBytes}，samples 是逐秒的 {at, sentBytes, receivedBytes}。
	get("/api/relay/traffic", func(_ *Ctx) (int, any) {
		since, sent, recv, samples := s.Traffic.Snapshot()
		// samples 必须是对象数组（面板读 t.samples.length 与每项的 at/sentBytes/receivedBytes）
		out := make([]any, 0, len(samples))
		for _, sm := range samples {
			out = append(out, map[string]any{
				"at": sm.At, "sentBytes": sm.SentBytes, "receivedBytes": sm.ReceivedBytes,
			})
		}
		return 200, map[string]any{
			"ok":            true,
			"since":         since,
			"sentBytes":     sent,
			"receivedBytes": recv,
			"samples":       out,
		}
	})
	// selfCheck：形状对齐 DSH 的 createSelfCheck().snapshot()
	//   { since, hostProcess, sidecarProcess, streams, mirror, credentials, unavailable }
	get("/api/relay/selfcheck", func(_ *Ctx) (int, any) {
		return 200, map[string]any{
			"ok":    true,
			"since": s.startedAtMs(),
			"hostProcess": map[string]any{
				"memory": nil, "uptimeMs": 0,
			},
			"sidecarProcess": map[string]any{
				"state": "off", "memory": nil, "pid": 0, "uptimeMs": 0,
			},
			"streams": map[string]any{
				"relaySseOpen": nil, "lanUpstreamOpen": nil,
			},
			"mirror": map[string]any{
				"cachedSessions": nil, "pushedAt": nil, "pushFailures": nil,
			},
			"credentials": map[string]any{
				"active": len(s.Credentials.List()),
			},
			"unavailable": []any{
				"kite-agent 不跑 sidecar，sidecarProcess/streams 这几格恒为 null",
			},
			// 兼容旧字段
			"checks":   []any{},
			"problems": []any{},
		}
	})
	get("/api/relay/public-ip", func(_ *Ctx) (int, any) {
		return 200, map[string]any{"ok": true, "ipv4": "", "ipv6": ""}
	})

	// ── 隧道/服务商能力：kite-agent 不实现，回空状态让面板降级 ──
	for _, p := range []string{
		"/api/relay/tailcat", "/api/relay/p2p", "/api/relay/frp/config",
		"/api/relay/cloudflare", "/api/relay/zeronews/account",
		"/api/relay/voice/config", "/api/relay/inbox/status",
		"/api/relay/update/status", "/api/relay/update/auto",
		"/api/relay/remote-computers", "/api/relay/probe-relays",
	} {
		get(p, func(_ *Ctx) (int, any) {
			return 200, map[string]any{"ok": true, "status": nil, "enabled": false, "available": false}
		})
	}
	// 动作类：明确回「不支持」，不让面板误以为成功
	for _, p := range []string{
		"/api/relay/tailcat/enabled", "/api/relay/tailcat/revoke",
		"/api/relay/p2p/enabled", "/api/relay/frp/stop", "/api/relay/frp/import",
		"/api/relay/restart-sidecar", "/api/relay/update/apply",
		"/api/relay/update/check", "/api/relay/update/ota/check",
		"/api/relay/update/ota/apply", "/api/relay/update/ota/status",
		"/api/relay/inbox/auto", "/api/relay/inbox/clear",
		"/api/relay/devices/history/clear", "/api/relay/panel/setup-network",
		"/api/relay/panel/network", "/api/relay/ai-diagnosis/launch",
		"/api/relay/ai-diagnosis/options", "/api/relay/feedback/direct",
	} {
		get(p, func(_ *Ctx) (int, any) {
			return 200, map[string]any{
				"ok": false,
				"error": map[string]any{
					"code": "unsupported", "message": "kite-agent 尚未支持该功能",
				},
			}
		})
	}
}

// relayStatus 是面板首屏最关键的接口。
//
// **字段必须齐全**：面板（lib/panel 的 React 页面）会直接索引
// `status.lan.enabled` / `status.tunnel.state` / `status.devices.*`，
// 少一个对象就是 undefined 取值 → 抛错 → 白屏（实测踩过）。
//
// 形状对齐 DSH 的 lib/relay/status.js 的 createStatusView。
func (s *Server) relayStatus(ctx *Ctx) (int, any) {
	cfg := s.RelayConfig()
	policy := s.PairingPolicy()
	if policy == PairingPolicyDeny {
		policy = "deny"
	} else {
		// DSH 的取值是 code / deny，没有 allow
		policy = "code"
	}
	devices := s.Credentials.List()
	live := 0
	for _, d := range devices {
		if d.Live(time.Now()) {
			live++
		}
	}
	port := s.LocalPort()
	enabled := policy != PairingPolicyDeny

	return 200, map[string]any{
		// ── 顶层 ──
		"ok":         true,
		"enabled":    enabled,
		"instanceId": s.InstanceID,
		// ★ 必须是 6 位**配对码**（`s.Code()`），不是票据（`s.Ticket()`）。
		//
		// 实测踩过：这里原来回的是票据，而 /api/relay/pairing 回的是 6 位码。
		// 面板用 `I = E?.pairingCode === e.pairingCode` 判断「状态里的码」与
		// 「二维码里的码」是否是同一张，两者永不相等 → I 恒为 false →
		// 二维码区域一直是 Spinner，用户看到的就是「一直显示拿不到二维码」。
		// DSH 的 status.pairingCode 也是 6 位数字（实测 "634487"）。
		"pairingCode":   s.Code(),
		"lastPairingAt": s.lastPairingAtMs(),
		// DSH 的 relayUrl 是空串（不是 null）：页面直接 `status.relayUrl || …`，
		// 给 null 也能跑，但为了形状一致统一回空串。
		"relayUrl":            cfg.RelayURL,
		"relayUrls":           relayURLList(cfg.RelayURL),
		"relayRoute":          nil,
		"name":                cfg.Name,
		"pairingPolicy":       policy,
		"lanPortFixed":        false,
		"lanPortLockReason":   "",
		"desktopPhoneIcon":    true,
		"desktopComputerIcon": true,
		"onboarded":           live > 0 || len(devices) > 0,
		// hostMetadata
		"os":            "linux",
		"platform":      "linux",
		"osVersion":     hostOSVersion(),
		"arch":          hostArch(),
		"appVersion":    Version,
		"localPort":     port,
		"panelUrl":      ctx.R.Host,
		"panelScope":    "public",
		"panelRevision": 1,
		"proto":         ProtoVersion,
		"serverTime":    time.Now().UnixMilli(),

		// ── 隧道：kite-agent 不接中转，明确 off ──
		"tunnel": map[string]any{
			"state":           "off",
			"error":           nil,
			"mirror":          true,
			"tunnelGuard":     "unknown",
			"blobTtlSeconds":  nil,
			"licenseSet":      false,
			"licenseRequired": false,
			"relayUrl":        nil,
		},
		"tunnelGuard": "unknown",
		"tailcat":     emptyTailcat(),
		"p2p":         emptyP2P(),
		"publicRelay": emptyPublicRelay(),

		// ── 隧道/插件状态：kite-agent 一个都不支持，但**页面会读这些键** ──
		//
		// 实测踩过：缺这些键时页面在渲染隧道卡片时会读 `undefined.running` 而抛错，
		// 整页白屏（不是只少一张卡）。所以即使不支持也要给完整空壳：available=false
		// 让页面显示「不可用」而不是崩。
		"cloudflare":      emptyCloudflare(port),
		"cloudflareNamed": emptyCloudflareNamed(port),
		"frp":             emptyFrp(),
		"zeroNews":        emptyZeroNews(),

		// ── 其余 DSH 顶层字段（页面读它们做展示/判断） ──
		"interactions":               map[string]any{},
		"ipVersionPolicy":            "ipv4-only",
		"lastMobileAt":               s.lastPairingAtMs(),
		"quicPilotEnabled":           false,
		"shellChanged":               false,
		"firstInstallPendingRestart": false,

		// ── lan：必须是个对象，页面直接取 .enabled/.state/.port ──
		"lan": map[string]any{
			// 实际在监听就是启用：`LANEnabled` 是配置意图，缺省 false 会让面板
			// 把 LAN 路线判成不可用（见 lanState 注释）。
			"enabled":        port > 0,
			"state":          lanState(cfg.LANEnabled, port),
			"port":           port,
			"adjusted":       false,
			"requestedPort":  requestedPort(cfg.LANPort, port),
			"ingressPort":    port,
			"bypassing":      false,
			"conflict":       "",
			"fallbackReason": "",
			"routeIssue":     "",
			// 这三个缺失时页面会读 `lan.discovery.state` 而抛错
			"error":     nil,
			"discovery": map[string]any{"state": "ready", "error": nil},
			"recovery":  map[string]any{"changedAt": 0, "recoveredAt": 0, "state": "unchanged"},
		},

		// ── sidecar：我们没有 sidecar，但字段要给 ──
		"sidecar": map[string]any{
			"state": "off",
			"scope": map[string]any{
				"worker": "restartable",
				"facade": "restartable",
				"host":   "needs-host-restart",
			},
			"restarts":     0,
			"restartedAt":  0,
			"restartError": nil,
		},
		"mirror": map[string]any{"pushedAt": 0, "ok": false, "error": nil},
		"desktopHalf": map[string]any{
			"clients": 0, "pokes": 0, "lastPokeAt": 0,
			"since": s.startedAtMs(), "readReceiptGets": 0, "readReceiptLastAt": 0,
			"desktopReadPosts": 0, "desktopReadLastAt": 0, "desktopReadIds": 0,
			"desktopReadCleared": 0, "clientReports": 0, "clientLastAt": 0,
			"clientSeenAt": 0,
			"client": map[string]any{
				"loaded": false, "effectUiSession": false, "effectSessions": false,
				"getUiSession": "", "getSessions": "", "lastError": "",
			},
		},
		"traffic": map[string]any{
			"sentBytes": 0, "receivedBytes": 0, "up": 0, "down": 0,
			"since": s.startedAtMs(),
		},

		// ── 设备 ──
		"devices": map[string]any{
			"total":      len(devices),
			"live":       live,
			"count":      len(devices),
			"lastSeenAt": s.lastPairingAtMs(),
		},
		"selfCheck": map[string]any{
			"ok": true, "since": s.startedAtMs(),
			"hostProcess": emptyHostProcess(),
			"sidecarProcess": map[string]any{
				"state": "off", "pid": 0, "uptimeMs": 0,
				"memory": map[string]any{
					"rss": 0, "heapTotal": 0, "heapUsed": 0,
					"external": 0, "arrayBuffers": 0, "heapSizeLimit": nil,
				},
			},
			"streams": map[string]any{
				"relaySseOpen": 0, "lanUpstreamOpen": 0, "lanSseOpen": 0,
			},
			"mirror": map[string]any{
				"pushedAt": 0, "ok": nil, "error": nil, "skippedBodies": 0,
				"skipReason": nil, "pushFailures": 0, "cachedSessions": 0,
				"cachedBytes": 0, "cachedBytesComplete": true, "cachedMessages": 0,
				"listActiveSessions": 0, "listAt": 0, "listSessions": 0, "listSubagents": 0,
			},
			"credentials": map[string]any{"active": live},
			"unavailable": []any{},
			"checks":      []any{},
			"problems":    []any{},
		},

		// 向后兼容：旧字段保留
		"lanEnabled": cfg.LANEnabled,
		"lanPort":    cfg.LANPort,
		// 真实可访问地址（面板直接展示，省得人肉拼 IP）
		"lanUrls":      lanURLList(port),
		"ipv6Urls":     localIPv6Candidates(port),
		"version":      Version,
		"hostPlatform": "linux",
	}
}

// nullableString 把空串转成 null（面板用 null 判断"未设置"）。
func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// relayURLList 返回地址列表（至少一个元素或空数组）。
func relayURLList(s string) []any {
	if s == "" {
		return []any{}
	}
	return []any{s}
}

// lanState 把开关翻译成面板认识的 state。
// lanState 返回局域网监听状态。
//
// ★ 判定依据是**端口**，不是 `LANEnabled` 这个配置项。
//
// 实测踩过：`LANEnabled` 默认 false（配置里从没写这个键），于是这里恒回 "off"。
// 面板用 `e.lan.state === 'listening'` 判断 LAN 路线可不可用，恒为 false 会让
// 「放行哪些路线」的勾选全灰、二维码区域出不来。
// kite-agent 只要起来了就监听 `[::]:port`，端口有效就是 listening。
func lanState(enabled bool, port int) string {
	if port <= 0 {
		return "off"
	}
	return "listening"
}

// hostOSVersion 返回内核版本（面板展示用）。
func hostOSVersion() string {
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// hostArch 返回架构。
func hostArch() string { return runtime.GOARCH }

// relayPairing 返回配对信息与二维码。
//
// 面板读的是 `pairingCode` 与 `svg`（还有 `lanUrls` / `routes` / `text`），
// **不是** `ticket` —— 实测缺 `pairingCode` 会让面板的续码判断一直不成立。
// 形状对齐 DSH 的 control-plane `/api/relay/pairing`。
func (s *Server) relayPairing(ctx *Ctx) (int, any) {
	cfg := s.RelayConfig()
	ticket := s.Ticket()
	port := s.LocalPort()
	lan := lanCandidateList(port)
	lanUrls := make([]any, 0, len(lan))
	for _, item := range lan {
		if m, ok := item.(map[string]any); ok {
			if u, ok := m["url"].(string); ok && u != "" {
				lanUrls = append(lanUrls, u)
			}
		}
	}

	// ★ 二维码内容必须是 `dshpair://v1?data=<URL 编码的 JSON>`。
	//
	// 对齐 DSH 的 pairingText()（lib/relay/pairing-payload.cjs:377）。
	// 实测踩过：早期版本直接编码裸 JSON，手机 App 报「这不是 DeepSeek Harness 配对二维码」
	// ——它是按这个自定义 scheme 识别的，不是按 JSON 内容。
	qrPayload := map[string]any{
		"type":       "dsh-pair",
		"version":    1,
		"name":       cfg.Name,
		"instanceId": s.InstanceID,
		"code":       s.Code(),
		"proto":      ProtoVersion,
		"ticket":     ticket,
		"relayUrl":   cfg.RelayURL,
		"lanUrls":    lanUrls,
	}
	raw := string(mustJSON(qrPayload))
	text := "dshpair://v1?data=" + urlQueryEscape(raw)
	svg := s.qrSVG(text)

	return 200, map[string]any{
		"ok":        true,
		"name":      cfg.Name,
		"relayUrl":  nullableString(cfg.RelayURL),
		"relayUrls": relayURLList(cfg.RelayURL),
		"lanUrls":   lanUrls,
		// ★ 面板取的是这一格（与 status.pairingCode 比对判断是否需要续码）
		// 注意它是 6 位数字码，不是 ticket。
		"pairingCode":     s.Code(),
		"lanPort":         port,
		"lanPortAdjusted": false,
		"routes":          []any{},
		"ipv6Candidates":  localIPv6Candidates(port),
		"directUrl":       "",
		"tcpUrl":          "",
		"tailcat":         nil,
		"text":            text,
		"svg":             svg,
		// 向后兼容
		"instanceId": s.InstanceID,
		"ticket":     ticket,
		"qr": map[string]any{
			"v":          2,
			"instanceId": s.InstanceID,
			"ticket":     ticket,
		},
		"pairPath":   "/api/mobile/v1/pair",
		"serverTime": time.Now().UnixMilli(),
	}
}

// relayPairingCheck 判断当前票据是否还能用（未被轮换）。
func (s *Server) relayPairingCheck(ctx *Ctx) (int, any) {
	ticket := ctx.Params.Get("ticket")
	ok := ticket != "" && ticket == s.Ticket()
	return 200, map[string]any{"ok": ok, "valid": ok}
}

// relayRegenerate 换一张票据（旧二维码立刻失效）。
func (s *Server) relayRegenerate(_ *Ctx) (int, any) {
	ticket, err := s.RotateTicket()
	if err != nil {
		return 500, map[string]any{"ok": false, "error": "换票据失败"}
	}
	return 200, map[string]any{
		"ok": true, "ticket": ticket, "pairingCode": s.Code(), "instanceId": s.InstanceID,
		"qr": map[string]any{"v": 2, "instanceId": s.InstanceID, "ticket": ticket, "code": s.Code()},
	}
}

// relayToggle 开关远程控制（这里等价于开关配对）。
func (s *Server) relayToggle(ctx *Ctx) (int, any) {
	enabled := true
	if v, ok := ctx.Body["enabled"].(bool); ok {
		enabled = v
	}
	if enabled {
		s.SetPairingPolicy("allow")
	} else {
		s.SetPairingPolicy(PairingPolicyDeny)
	}
	return 200, map[string]any{"ok": true, "enabled": enabled, "pairingPolicy": s.PairingPolicy()}
}

// relayConfigSet 写配置。
func (s *Server) relayConfigSet(ctx *Ctx) (int, any) {
	cfg := s.RelayConfig()
	if v, ok := ctx.Body["relayUrl"].(string); ok {
		cfg.RelayURL = v
	}
	if v, ok := ctx.Body["lanEnabled"].(bool); ok {
		cfg.LANEnabled = v
	}
	if v, ok := ctx.Body["lanPort"].(float64); ok {
		cfg.LANPort = int(v)
	}
	if v, ok := ctx.Body["name"].(string); ok {
		cfg.Name = strings.TrimSpace(v)
	}
	if v, ok := ctx.Body["pairingPolicy"].(string); ok && v != "" {
		cfg.PairingPolicy = v
	}
	if cfg.PairingPolicy == "" {
		cfg.PairingPolicy = "allow"
	}
	s.SetRelayConfig(cfg)
	return 200, map[string]any{"ok": true, "config": s.RelayConfig()}
}

// relayDevices 返回设备清单（对面板展示）。
//
// ★ 两种视图，靠 `?history=1` 区分（面板就是这么调的）：
//
//	GET /api/relay/devices            → 活跃设备 + 顶层 revokedCount
//	GET /api/relay/devices?history=1  → 已解绑 / 已过期的历史
//
// 实测踩过：以前忽略 `?history=1`，两种视图拿到的是同一份数据 ——
// 面板的「历史 · 已解绑」区块显示的是全部设备，活跃列表也照显示已解绑的。
//
// 另外顶层必须有 `revokedCount`：面板用它判断「解绑数变没变」来决定是否刷新历史。
func (s *Server) relayDevices(ctx *Ctx) (int, any) {
	history := ctx.Params.Get("history") == "1"
	list := s.Credentials.List()
	now := time.Now()
	out := make([]map[string]any, 0, len(list))
	revokedCount := 0
	for _, d := range list {
		isRevoked := d.RevokedAt != 0
		isExpired := d.ExpiresAt != 0 && d.ExpiresAt <= now.UnixMilli()
		if isRevoked || isExpired {
			revokedCount++
		}
		// 历史视图只保留最近 30 天（对齐面板的 historyRetention 文案）
		if history {
			if !isRevoked && !isExpired {
				continue
			}
			endedAt := d.RevokedAt
			if endedAt == 0 {
				endedAt = d.ExpiresAt
			}
			if endedAt > 0 && endedAt < now.Add(-deviceHistoryRetention).UnixMilli() {
				continue
			}
		} else if isRevoked || isExpired {
			// 活跃视图不含已解绑 / 已过期的
			continue
		}
		// ★ `kind` 是面板判断设备状态的主键：`active` / `revoked` / `expired`。
		//
		// 实测踩过：只给布尔 `revoked` 时，面板的
		// `(devices ?? []).filter(e => e.kind === 'revoked' || e.kind === 'expired')`
		// 恒为空数组，于是「解除绑定」后设备仍留在活跃列表里。
		kind := "active"
		switch {
		case d.RevokedAt != 0:
			kind = "revoked"
		case d.ExpiresAt != 0 && d.ExpiresAt <= now.UnixMilli():
			kind = "expired"
		}
		out = append(out, map[string]any{
			"deviceId":     d.DeviceID,
			"name":         d.Name,
			"platform":     d.Platform,
			"osVersion":    d.OSVersion,
			"appVersion":   d.AppVersion,
			"model":        d.Model,
			"createdAt":    d.CreatedAt,
			"lastSeenAt":   d.LastInteractionAt,
			"expiresAt":    d.ExpiresAt,
			"kind":         kind,
			"revokedAt":    d.RevokedAt,
			"revoked":      d.RevokedAt != 0,
			"live":         d.Live(now),
			"hasDeviceKey": d.DeviceKey != "",
		})
	}
	return 200, map[string]any{
		"ok":           true,
		"serverNow":    time.Now().UnixMilli(),
		"devices":      out,
		"total":        len(out),
		"revokedCount": revokedCount,
	}
}

// deviceHistoryRetention 是历史设备的保留期。
//
// 与面板的 `panel.devices.historyRetention`（`只保留最近 {days} 天`，days=30）一致。
const deviceHistoryRetention = 30 * 24 * time.Hour

// relayRevokeDevice 吊销一台设备。
func (s *Server) relayRevokeDevice(ctx *Ctx) (int, any) {
	deviceID := strField(ctx.Body, "deviceId")
	if deviceID == "" {
		return 200, map[string]any{"ok": false, "error": "缺少 deviceId"}
	}
	n, err := s.Credentials.RevokeByDevice(deviceID)
	if err != nil {
		return 500, map[string]any{"ok": false, "error": err.Error()}
	}
	// `closed` 是「因此断开的活动连接数」：面板读它决定文案是
	// `unbindDoneClosed`（有连接被断开）还是 `unbindDone`（只是标记吊销）。
	return 200, map[string]any{"ok": true, "revoked": n, "closed": 0}
}

// relayAddresses 返回可达地址。
//
// **字段名必须与 DSH 一致**（port / preferred / manual / manualIpv6 / manualIpv4 /
// manualTcp / lan / public / ipv6）。实测踩过：早期版本回的是 `{addresses:[...]}`，
// 面板去取 `data.lan.map(...)` 时 undefined 直接抛错，页面被错误边界吞成白屏。
func (s *Server) relayAddresses(_ *Ctx) (int, any) {
	port := s.LocalPort()
	lan := lanCandidateList(port)
	pub := lanCandidateList(port)
	return 200, map[string]any{
		"ok":                   true,
		"port":                 port,
		"preferred":            "",
		"manual":               "",
		"manualIpv6":           "",
		"manualIpv4":           "",
		"manualTcp":            "",
		"localFrpcPath":        "",
		"localCloudflaredPath": "",
		"lan":                  lan,
		"public":               pub,
		"ipv6":                 []any{},
	}
}

// lanCandidateList 生成局域网候选（形状对齐 DSH 的 toCandidates）：
//
//	{url, interface, family, address}
func lanCandidateList(port int) []any {
	out := []any{}
	if port <= 0 {
		return out
	}
	for _, ip := range localIPv4() {
		out = append(out, map[string]any{
			"url":       "http://" + ip + ":" + itoa(port),
			"interface": "",
			"family":    "IPv4",
			"address":   ip,
		})
	}
	return out
}

// relayLoopback 返回回环地址。
func (s *Server) relayLoopback(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok": true, "url": "http://127.0.0.1:" + itoa(s.LocalPort()),
	}
}

// relayOnboarded 返回引导状态（面板用来决定是否显示引导页）。
func (s *Server) relayOnboarded(_ *Ctx) (int, any) {
	// 有过配对记录即视为已完成引导
	onboarded := len(s.Credentials.List()) > 0
	return 200, map[string]any{"ok": true, "onboarded": onboarded}
}

// LocalPort 返回监听端口（供面板构造地址）。
func (s *Server) LocalPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localPort
}

// SetLocalPort 记录实际监听端口。
func (s *Server) SetLocalPort(p int) {
	s.mu.Lock()
	s.localPort = p
	s.mu.Unlock()
}

// localIPv4 返回**适合给手机直连**的局域网 IPv4 地址。
//
// 判据对齐 DSH 的 `isLanCandidateAddress` + `isVpnInterface`：
//
//	收：10/8、192.168/16、172.16/12 三段私网
//	丢：回环、169.254 链路本地、组播、以及 docker/veth/网桥/tun 这类虚拟网卡
//
// 实测踩过：容器里会看到 docker 的 10.88.x（与本机局域网地址同时出现），
// 把它塞进 lanUrls 会让手机先试一个永远拨不通的地址，配对直接超时。
func localIPv4() []string {
	out := []string{}
	ifaces, err := netInterfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		// 跳过 down 的网卡
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if isVirtualInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, raw := range addrs {
			ip := raw
			if i := strings.IndexByte(ip, '/'); i > 0 {
				ip = ip[:i]
			}
			if !isLANAddress(ip) {
				continue
			}
			out = append(out, ip)
		}
	}
	return out
}

// isLANAddress 判断 IPv4 是否落在 RFC1918 私网段。
func isLANAddress(ip string) bool {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return false
	}
	var oct [4]int
	for i, p := range parts {
		n := 0
		if p == "" {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
		}
		if n > 255 {
			return false
		}
		oct[i] = n
	}
	switch {
	case oct[0] == 10: // 10/8
		return true
	case oct[0] == 192 && oct[1] == 168: // 192.168/16
		return true
	case oct[0] == 172 && oct[1] >= 16 && oct[1] <= 31: // 172.16/12
		return true
	}
	return false
}

// virtualIfacePrefixes 是「不是真实局域网出口」的网卡名前缀。
//
// 依据 DSH 的 isVpnInterface / isOverlayInterface 同类规则，加上容器常见的前缀。
var virtualIfacePrefixes = []string{
	"lo", "docker", "veth", "br-", "virbr", "cni", "flannel", "cali",
	"tun", "tap", "wg", "tailscale", "zt", "utun", "vnic", "bridge",
}

// isVirtualInterface 判断网卡名是否属于虚拟/隧道类。
func isVirtualInterface(name string) bool {
	n := strings.ToLower(name)
	for _, p := range virtualIfacePrefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// startedAtMs 返回进程启动时间戳（用于 traffic/selfCheck 的 since）。
func (s *Server) startedAtMs() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startedAt
}

// handleConnectionInfo 是 GET /api/mobile/v1/connection-info。
//
// App 在配对后与网络切换时使用它，形状对齐 DSH 的 mobile-api.js（第 1147 行）：
//
//	{ok, instanceId, name, relayUrl, relayUrls, relayConfigUrls, remoteEnabled,
//	 lanUrls, lanCandidates, directUrl, cloudflareUrl, ipv6Candidates, tcpUrl,
//	 updatedAt, lastSeen}
//
// 几个容易写错的点（都按 DSH 的注释来）：
//   - `lanUrls` / `lanCandidates` 是**字符串数组**（面板的 /api/relay/addresses 才是对象数组）
//   - `tcpUrl` **始终带这一格**（没配就是空串）：手机据此分清「老宿主不认识这格」与
//     「电脑上把目标清掉了」；只在有值时才报，会让「清空」永远传不下去
//   - `relayConfigUrls` 与 `remoteEnabled` 是**配置组**，必须与运行线路（relayUrl）分开报：
//     只看运行线路的话，清空配置后旧隧道还没断干净的那几秒会把老地址再报一次
func (s *Server) handleConnectionInfo(_ *Ctx) (int, any) {
	cfg := s.RelayConfig()
	port := s.LocalPort()
	lan := lanURLList(port)
	relayURL := strings.TrimSpace(cfg.RelayURL)

	relayURLs := []any{}
	if relayURL != "" {
		relayURLs = append(relayURLs, relayURL)
	}
	relayConfigURLs := []any{}
	if relayURL != "" {
		relayConfigURLs = append(relayConfigURLs, relayURL)
	}

	now := time.Now().UnixMilli()
	return 200, map[string]any{
		"ok":         true,
		"instanceId": s.InstanceID,
		"name":       cfg.Name,
		"relayUrl":   nullableString(relayURL),
		"relayUrls":  relayURLs,
		// 配置组与远程开关（与心跳同源）
		"relayConfigUrls": relayConfigURLs,
		"remoteEnabled":   s.PairingPolicy() != PairingPolicyDeny,
		// 直连候选：字符串数组
		"lanUrls":       lan,
		"lanCandidates": lan,
		// 手填直连地址（本项目暂不支持手填，给空串表示「没配」）
		"directUrl": "",
		// Cloudflare 兜底（未实现）
		"cloudflareUrl":  "",
		"ipv6Candidates": localIPv6Candidates(port),
		// TCP 直连（未实现，但这一格必须始终存在）
		"tcpUrl":    "",
		"updatedAt": now,
		"lastSeen":  now,
	}
}

// lanURLList 返回局域网直连候选的**字符串数组**（给 connection-info / 配对比）。
func lanURLList(port int) []any {
	out := []any{}
	if port <= 0 {
		return out
	}
	for _, ip := range localIPv4() {
		out = append(out, "http://"+ip+":"+itoa(port))
	}
	return out
}

// netInterface 是简化后的网卡视图（便于测试替换）。
type netInterface struct {
	Name  string
	Flags net.Flags
	addrs []string
}

// Addrs 返回地址串。
func (n netInterface) Addrs() ([]string, error) { return n.addrs, nil }

// netInterfaces 返回本机网卡（包成变量便于测试替换）。
var netInterfaces = func() ([]netInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]netInterface, 0, len(ifaces))
	for _, i := range ifaces {
		out = append(out, netInterface{Name: i.Name, Flags: i.Flags, addrs: ifaceAddrs(i)})
	}
	return out, nil
}

// ifaceAddrs 取网卡的地址串。
func ifaceAddrs(i net.Interface) []string {
	addrs, err := i.Addrs()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.String())
	}
	return out
}

// qrSVG 生成二维码**SVG 字符串**（不是 data URI）。
//
// ★ 字段名虽然叫 svg，但内容是**内联 SVG 标记**，面板会校验：
//
//	if (r?.ok !== true || typeof r.svg !== 'string' || !r.svg.includes('<svg'))
//	    throw new sp(Q('panel.pairing.qrFailed'), 'pairing_invalid', ...)
//
// 实测踩过：以前回的是 `data:image/png;base64,…`，`includes('<svg')` 直接 false，
// 面板抛 qrFailed —— 表现就是「二维码区域是空的/不显示」。
//
// 参数对齐 DSH：纠错等级 M、静区 4 个模块。DSH 的注释写明静区从 2 加到 4 是因为
// 屏幕反光 / 隔着膜时半个模块宽的白边不够定位。
func (s *Server) qrSVG(text string) string {
	if text == "" {
		return ""
	}
	q, err := qrcode.New(text, qrcode.Medium)
	if err != nil {
		return ""
	}
	q.DisableBorder = false
	// go-qrcode 只出 PNG，SVG 得自己用位图矩阵画。
	//
	// 为什么不用 `<image href="data:image/png;base64,...">` 套一层：
	// 那样渲染出来仍是位图，手机上放大就糊；且面板可能直接把这个字符串
	// 塞进 innerHTML，嵌 base64 在部分 WebView 里有长度限制。
	// 用 <rect> 拼是真矢量，任意缩放下边缘都锐利。
	return bitmapToSVG(q.Bitmap(), 4)
}

// bitmapToSVG 把 QR 位图矩阵画成 SVG。
//
// quietZone 是静区（白边）模块数：DSH 从 2 加到 4，理由是屏幕反光 / 隔着膜时
// 半个模块宽的白边不够扫描器定位。
func bitmapToSVG(bitmap [][]bool, quietZone int) string {
	if len(bitmap) == 0 {
		return ""
	}
	n := len(bitmap)
	size := n + quietZone*2

	var b strings.Builder
	// 一次写一个 path 而不是 n² 个 rect：同样内容字节数少一个数量级，
	// 4.27 MB 的面板里内联这张图不会撕裂布局。
	//
	// ★ 必须同时给 width/height（100%）与 preserveAspectRatio。
	//
	// 实测踩过：只有 viewBox 时，面板容器 `h-[min(64vh,560px)]` 在手机上会把
	// 高度撑到 64vh（比如 800px 高就是 512px），而宽度没有约束 → 二维码溢出屏幕；
	// 且缺 preserveAspectRatio 时 SVG 会被**非等比拉伸**，扫不出来。
	// DSH 用 qrcode 的 `width: 1024` 生成，SVG 自带 width/height，所以没这个坑。
	b.Grow(n * n * 12)
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="100%" height="100%" viewBox="0 0 `)
	b.WriteString(strconv.Itoa(size))
	b.WriteString(` `)
	b.WriteString(strconv.Itoa(size))
	b.WriteString(`" preserveAspectRatio="xMidYMid meet" shape-rendering="crispEdges" role="img" aria-label="pairing QR code">`)
	b.WriteString(`<rect width="100%" height="100%" fill="#fff"/>`)
	b.WriteString(`<path fill="#000" d="`)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if !bitmap[y][x] {
				continue
			}
			b.WriteString("M")
			b.WriteString(strconv.Itoa(x + quietZone))
			b.WriteString(",")
			b.WriteString(strconv.Itoa(y + quietZone))
			b.WriteString("h1v1h-1z")
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}

// relayUnsupported 是"承认路由存在但不支持"的统一回包。
//
// 面板调 62 个 /api/relay/*；没实现的**不能 404**——404 会让页面在加载阶段抛错，
// 而 {ok:false, code:"unsupported"} 会让它降级成"该功能不可用"。
func relayUnsupported(what string) (int, any) {
	return 200, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code": "unsupported", "message": "kite-agent 尚未支持：" + what,
		},
	}
}

// setupFields 是允许写入的字段（对齐 DSH 的 FIELDS）。
var setupFields = []string{
	"step", "appStep", "scope", "billing", "region", "workspace", "model",
	"instanceId", "orderId", "imageId", "serverIp", "frpPorts", "bandwidth", "term",
	"vpcId", "vSwitchId", "securityGroupId", "allocationId", "keyPairName", "keyFile", "keyFiles",
	"instanceCreatedAt",
	"sessionId", "notice", "noticeAt", "done", "lastDeviceCheck",
}

// setupState 返回当前引导状态（没有就空对象）。
func (s *Server) setupState() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentSetup == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(s.agentSetup))
	for k, v := range s.agentSetup {
		out[k] = v
	}
	return out
}

// relayAgentSetupState 是 GET/POST /api/relay/agent/setup-state。
//
// 面板的引导流程会读写这个状态。kite-agent 不实现阿里云部署，
// 但**状态接口必须存在**：页面一进来就会 GET 它，404 会让引导页直接报错。
// 返回空状态（step=0、done=false）等价于"还没开始搭"。
func (s *Server) relayAgentSetupState(ctx *Ctx) (int, any) {
	if ctx.R.Method != "POST" {
		return 200, map[string]any{"ok": true, "state": s.setupState()}
	}
	allowed := map[string]bool{}
	for _, f := range setupFields {
		allowed[f] = true
	}
	allowed["updatedAt"] = true
	var unknown []string
	for k := range ctx.Body {
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		return 400, map[string]any{
			"ok": false,
			"error": map[string]any{
				"code": "bad-request", "message": "不接受的字段：" + strings.Join(unknown, ", "),
			},
		}
	}
	s.mu.Lock()
	if s.agentSetup == nil {
		s.agentSetup = map[string]any{}
	}
	prevStep := s.agentSetup["step"]
	for k, v := range ctx.Body {
		s.agentSetup[k] = v
	}
	if prevStep != s.agentSetup["step"] {
		delete(s.agentSetup, "notice")
		delete(s.agentSetup, "noticeAt")
	}
	next := make(map[string]any, len(s.agentSetup))
	for k, v := range s.agentSetup {
		next[k] = v
	}
	s.mu.Unlock()
	return 200, map[string]any{"ok": true, "state": next}
}

// RegisterPanelFallback 注册面板其余接口的兜底。
func (s *Server) RegisterPanelFallback() {
	s.Routes["/api/relay/agent/setup-state"] = s.relayAgentSetupState
	for _, p := range []string{
		"/api/relay/agent/ai-launch", "/api/relay/agent/ai-options",
		"/api/relay/agent/aliyun-oauth", "/api/relay/agent/aliyun-credential",
		"/api/relay/agent/setup-balance", "/api/relay/agent/setup-deploy",
		"/api/relay/agent/setup-frpc", "/api/relay/agent/setup-notify",
		"/api/relay/agent/setup-prepare", "/api/relay/agent/setup-realname",
		"/api/relay/agent/setup-regions", "/api/relay/agent/setup-session-archive",
		"/api/relay/agent/setup-instance", "/api/relay/agent/setup-ssh",
		"/api/relay/agent/setup-verify",
	} {
		path := p
		s.Routes[path] = func(_ *Ctx) (int, any) {
			return relayUnsupported(strings.TrimPrefix(path, "/api/relay/"))
		}
	}
}

// localIPv6Candidates 返回**公网 IPv6** 直连候选（形如 http://[2409:...]:3081）。
//
// 这是本项目「链接部分」的关键：手机在蜂窝网络下往往也有公网 IPv6，
// 而家庭宽带的公网 IPv6 可以直接被访问 —— 完全不需要中转或内网穿透。
//
// 只收 global unicast（2000::/3 范围内的 240x/260x/2a0x 等），排除：
//   - fe80::/10 链路本地（只能同链路用）
//   - fc00::/7 ULA（私有，等价于 IPv4 的私网，手机拨不到）
//   - 虚拟网卡（docker/veth/tun… 与 IPv4 同一套规则）
func localIPv6Candidates(port int) []any {
	out := []any{}
	if port <= 0 {
		return out
	}
	ifaces, err := netInterfaces()
	if err != nil {
		return out
	}
	seen := map[string]bool{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if isVirtualInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, raw := range addrs {
			ip := raw
			if i := strings.IndexByte(ip, '/'); i > 0 {
				ip = ip[:i]
			}
			if !isGlobalIPv6(ip) || seen[ip] {
				continue
			}
			seen[ip] = true
			out = append(out, "http://["+ip+"]:"+itoa(port))
		}
	}
	return out
}

// isGlobalIPv6 判断是否为可公网访问的 IPv6 单播地址。
func isGlobalIPv6(ip string) bool {
	// 必须含两个以上冒号
	if strings.Count(ip, ":") < 2 {
		return false
	}
	first, err := firstIPv6Group(ip)
	if err != nil {
		return false
	}
	switch {
	case first == 0xfe80, first == 0xfe80&0xffc0: // fe80::/10 链路本地
		return false
	case first&0xfe00 == 0xfc00: // fc00::/7 ULA
		return false
	case first&0xe000 == 0x2000: // 2000::/3 全球单播
		return true
	}
	return false
}

// firstIPv6Group 取 IPv6 地址的第一段（十六进制）。
func firstIPv6Group(ip string) (int, error) {
	i := strings.IndexByte(ip, ':')
	if i <= 0 {
		if strings.HasPrefix(ip, "::") {
			return 0, nil
		}
		return 0, nil
	}
	g := ip[:i]
	if g == "" {
		return 0, nil
	}
	n := 0
	for _, c := range g {
		n <<= 4
		switch {
		case c >= '0' && c <= '9':
			n += int(c - '0')
		case c >= 'a' && c <= 'f':
			n += int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			n += int(c-'A') + 10
		default:
			return 0, errBadHex
		}
	}
	return n, nil
}

// errBadHex 是 IPv6 段解析失败。
var errBadHex = &serverError{"无效的 IPv6 段"}

// localOnly（说明）——真正的判定在 isLocalOrPrivateIP。
//
// **这是暴露到公网前的必要约束**：本项目监听 [::]（双栈），公网 IPv6 可直达，
// 而 `/api/relay/*` 是免鉴权的（配对票据、设备清单、连接配置都在里面）。
// DSH 的 control-plane 用同一个函数（`localOnly(...)`）保护这组接口。
//
// 放行：127.0.0.1 / ::1、RFC1918 私网（10/8、172.16/12、192.168/16）、链路本地
// 拒绝：其它一切（含公网 IPv4 / 全球单播 IPv6），回 403
// isLocalOrPrivateIP 判断请求来源是否为本机或私网。
func isLocalOrPrivateIP(remoteAddr string) bool {
	host := remoteAddr
	if i := strings.LastIndexByte(remoteAddr, ':'); i > 0 && !strings.Contains(remoteAddr[i:], "]") {
		// 去掉端口（IPv4:port 或 [v6]:port）
		if !strings.HasPrefix(remoteAddr, "[") {
			host = remoteAddr[:i]
		} else if j := strings.LastIndexByte(remoteAddr, ']'); j > 0 {
			host = remoteAddr[1:j]
		}
	} else if strings.HasPrefix(remoteAddr, "[") {
		if j := strings.LastIndexByte(remoteAddr, ']'); j > 0 {
			host = remoteAddr[1:j]
		}
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	// 回环
	if host == "::1" || strings.HasPrefix(host, "127.") {
		return true
	}
	// IPv4 私网
	if isLANAddress(host) {
		return true
	}
	// IPv4 链路本地 169.254/16
	if strings.HasPrefix(host, "169.254.") {
		return true
	}
	// IPv6 链路本地 fe80::/10
	lower := strings.ToLower(host)
	if strings.HasPrefix(lower, "fe80:") || strings.HasPrefix(lower, "fe8") ||
		strings.HasPrefix(lower, "fe9") || strings.HasPrefix(lower, "fea") || strings.HasPrefix(lower, "feb") {
		return true
	}
	return false
}

// guardLocalOnly 是包一层：非本机/私网请求直接 403。
func (s *Server) guardLocalOnly(h HandlerFunc) HandlerFunc {
	return func(ctx *Ctx) (int, any) {
		if !isLocalOrPrivateIP(ctx.R.RemoteAddr) {
			return 403, map[string]any{
				"ok": false,
				"error": map[string]any{
					"code":    "local-only",
					"message": "该接口只允许本机或局域网访问",
				},
			}
		}
		// ★ 面板走的是**明文 JSON**，不是 v2 信封 —— `ctx.Body` 在这里一定是空的。
		//
		// 实测踩过：`POST /api/relay/devices/revoke` 面板传 `{deviceId}`，
		// handler 里 `strField(ctx.Body, "deviceId")` 拿到空串，回「缺少 deviceId」，
		// 于是「解除绑定」按钮点了没反应。
		if ctx.Body == nil && ctx.R.Method != http.MethodGet {
			ctx.Body = readPlainJSON(ctx.R)
		}
		return h(ctx)
	}
}

// readPlainJSON 读明文 JSON 请求体（面板用）。
//
// 上限 1 MB：面板的请求都是小对象，给大了只是浪费内存。
func readPlainJSON(r *http.Request) map[string]any {
	if r == nil || r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil
	}
	return out
}

// GuardRelayRoutes 给全部 /api/relay/* 套上 localOnly。
//
// 必须在 RegisterRelayRoutes / RegisterPanelFallback 之后调用。
func (s *Server) GuardRelayRoutes() {
	for path, h := range s.Routes {
		if strings.HasPrefix(path, "/api/relay/") {
			s.Routes[path] = s.guardLocalOnly(h)
		}
	}
}

// emptyCloudflare 返回 cloudflared 隧道的空状态（不可用）。
func emptyCloudflare(port int) map[string]any {
	return map[string]any{
		"available": false, "running": false, "pid": nil, "url": "", "error": "",
		"startedAt": 0, "starting": false, "retrying": false, "waitingForPort": false,
		"connectingForMs": 0, "enabled": false, "downloadedBytes": 0, "totalBytes": 0,
	}
}

// emptyCloudflareNamed 返回命名隧道的空状态（不可用）。
func emptyCloudflareNamed(port int) map[string]any {
	return map[string]any{
		"available": false, "running": false, "pid": nil, "url": "", "error": "",
		"startedAt": 0, "starting": false, "retrying": false, "waitingForPort": false,
		"enabled": false, "localPort": port, "configured": false, "mode": "",
		"hostname": "", "tunnelId": "",
		"external": map[string]any{
			"supported": false, "unit": "cloudflared-mobile", "active": false,
			"state": "unknown", "subState": "", "pid": nil, "since": nil,
			"cachedAt": 0, "error": nil,
		},
	}
}

// emptyFrp 返回 frp 隧道的空状态（不可用）。
func emptyFrp() map[string]any {
	return map[string]any{
		"available": false, "running": false, "pid": nil, "binaryPath": "",
		"alternateBinaryPath": "", "exitCode": nil, "exitOutput": "", "error": "",
		"startedAt": 0, "configPresent": false, "enabled": false, "starting": false,
		"retrying": false, "waitingForPort": false, "localPort": 0, "remoteAddress": "",
		"downloadedBytes": 0, "totalBytes": 0,
	}
}

// emptyZeroNews 返回 zero-news 隧道的空状态（不可用）。
func emptyZeroNews() map[string]any {
	return map[string]any{
		"available": false, "running": false, "phase": "off", "url": "", "error": "",
		"errorReason": "", "retryable": true, "configured": false, "clientId": "",
		"node": "", "identityAdopted": false, "publicReachable": nil, "tunnelLocalPort": 0,
	}
}

// emptyTailcat 返回 Tailcat 隧道的空状态。
//
// ★ 不能返回 nil：页面会读 `status.tailcat.enabled` / `.running`，
// null 上一读就抛 TypeError，React 卸载整棵树 —— 用户看到的就是白屏。
func emptyTailcat() map[string]any {
	return map[string]any{
		"available": false, "enabled": false, "running": false, "ready": false,
		"address": "", "paired": 0, "error": "", "instanceId": "",
		"instanceChanges": 0, "directResetReason": "", "directPeers": []any{},
		"targetPort": 0,
	}
}

// emptyP2P 返回 P2P 直连的空状态。
func emptyP2P() map[string]any {
	return map[string]any{
		"available": false, "enabled": false, "ready": false, "started": false,
		"url": "", "path": "", "active": false, "detail": "",
		"candidates": []any{}, "publicKey": "", "error": "", "peers": []any{},
	}
}

// emptyPublicRelay 返回公网中转的空状态。
func emptyPublicRelay() map[string]any {
	return map[string]any{
		"phase": "off", "connected": false, "url": "", "id": "",
		"capabilities": []any{}, "connectedAt": 0, "candidates": 0,
		"registrations": 0, "sentBytes": 0, "receivedBytes": 0,
		"droppedBinary": 0, "droppedRate": 0,
	}
}

// emptyHostProcess 返回宿主进程内存快照的空壳。
//
// 页面会读 `selfCheck.hostProcess.rss` 等字段渲染占用卡片，字段缺失时显示 NaN。
func emptyHostProcess() map[string]any {
	return map[string]any{
		"scope":         "host-process",
		"caveat":        "kite-agent 是独立进程，这里是它自己的占用",
		"rss":           0,
		"heapTotal":     0,
		"heapUsed":      0,
		"external":      0,
		"arrayBuffers":  0,
		"heapSizeLimit": 0,
		"startedAt":     0,
		"uptimeMs":      0,
	}
}

// requestedPort 返回「用户请求的端口」。
//
// 没配过（0）时回实际监听端口：面板拿它跟 `port` 比对判断有没有发生端口回退，
// 回 0 会被当成「请求 0 被改到 3081」，平白多一条 portFallback 提示。
func requestedPort(configured, actual int) int {
	if configured > 0 {
		return configured
	}
	return actual
}
