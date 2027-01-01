// Command probe 是一个 AI-HUB 协议的**客户端探测工具**。
//
// 用途：
//   - 验证 kite-agent serve 的配对与信封链路是否正常（不依赖手机 App）
//   - 调试时手工打某个端点
//
// 它实现了协议 v2 的客户端侧：HKDF 派生、AES-256-GCM 封装、规范串签名。
// 因为只用标准库，可以单独 `go run` 而不引入依赖。
//
// 用法：
//
//	go run ./cmd/probe -addr http://127.0.0.1:3081 -ticket <票据> -pair
//	go run ./cmd/probe -addr http://127.0.0.1:3081 -token <凭据> -key-id <id> -device-key <b64url> -call status
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"kite-agent/internal/aihub"
)

func main() {
	var (
		addr       = flag.String("addr", "http://127.0.0.1:3081", "宿主地址")
		doPair     = flag.Bool("pair", false, "执行配对")
		ticket     = flag.String("ticket", "", "配对票据（配对时必需）")
		token      = flag.String("token", "", "设备凭据")
		keyID      = flag.String("key-id", "", "设备密钥标识")
		deviceKey  = flag.String("device-key", "", "设备主密钥（base64url）")
		callPath   = flag.String("call", "", "要调用的端点（不含 /api/mobile/v1/ 前缀）")
		callBody   = flag.String("body", "", "请求体 JSON")
		callQuery  = flag.String("query", "", "查询串（不含 ?）")
		saveTo     = flag.String("save", "", "把配对结果写到这个文件（含 token/key-id/device-key）")
		loadFrom   = flag.String("load", "", "从这个文件读配对结果")
		instanceID = flag.String("instance", "", "实例号（配对时可选校验）")
		streamPath = flag.String("stream", "", "订阅 SSE 流（如 session/stream?sessionId=…），打印解开的帧")
	)
	flag.Parse()

	c := &client{
		addr:       strings.TrimRight(*addr, "/"),
		token:      *token,
		keyID:      *keyID,
		instanceID: *instanceID,
	}
	if *deviceKey != "" {
		dk, err := base64.RawURLEncoding.DecodeString(*deviceKey)
		if err != nil {
			fail(fmt.Errorf("deviceKey 不是合法 base64url: %w", err))
		}
		c.deviceKey = dk
	}
	if *loadFrom != "" {
		if err := c.load(*loadFrom); err != nil {
			fail(err)
		}
	}
	if *instanceID != "" {
		c.instanceID = *instanceID
	}

	switch {
	case *streamPath != "":
		if err := c.stream(*streamPath); err != nil {
			fail(err)
		}

	case *doPair:
		if *ticket == "" {
			fail(fmt.Errorf("配对需要 -ticket"))
		}
		if err := c.pair(*ticket); err != nil {
			fail(err)
		}
		fmt.Printf("配对成功\n  实例号 %s\n  deviceId %s\n  token %s\n  keyId %s\n  deviceKey %s\n",
			c.instanceID, c.deviceID, c.token, c.keyID, base64.RawURLEncoding.EncodeToString(c.deviceKey))
		if *saveTo != "" {
			if err := c.save(*saveTo); err != nil {
				fail(err)
			}
			fmt.Printf("  已保存到 %s\n", *saveTo)
		}

	case *callPath != "":
		if c.token == "" {
			fail(fmt.Errorf("调用端点需要 -token（或 -load）"))
		}
		var bodyObj map[string]any
		if *callBody != "" {
			if err := json.Unmarshal([]byte(*callBody), &bodyObj); err != nil {
				fail(fmt.Errorf("请求体不是合法 JSON: %w", err))
			}
		}
		status, resp, err := c.call("POST", *callPath, *callQuery, bodyObj)
		if err != nil {
			fail(err)
		}
		out, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Printf("HTTP %d\n%s\n", status, out)

	default:
		flag.Usage()
		os.Exit(2)
	}
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "失败: %v\n", err)
	os.Exit(1)
}

type client struct {
	addr       string
	instanceID string
	token      string
	keyID      string
	deviceID   string
	deviceKey  []byte
}

type saved struct {
	Addr       string `json:"addr"`
	InstanceID string `json:"instanceId"`
	Token      string `json:"token"`
	KeyID      string `json:"keyId"`
	DeviceKey  string `json:"deviceKey"`
	DeviceID   string `json:"deviceId"`
}

func (c *client) save(path string) error {
	body, _ := json.MarshalIndent(saved{
		Addr: c.addr, InstanceID: c.instanceID, Token: c.token,
		KeyID: c.keyID, DeviceID: c.deviceID,
		DeviceKey: base64.RawURLEncoding.EncodeToString(c.deviceKey),
	}, "", "  ")
	return os.WriteFile(path, body, 0o600)
}

func (c *client) load(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var s saved
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	c.addr = strings.TrimRight(s.Addr, "/")
	c.instanceID = s.InstanceID
	c.token = s.Token
	c.keyID = s.KeyID
	c.deviceID = s.DeviceID
	dk, err := base64.RawURLEncoding.DecodeString(s.DeviceKey)
	if err != nil {
		return fmt.Errorf("deviceKey 解码失败: %w", err)
	}
	c.deviceKey = dk
	return nil
}

// pair 执行一次完整配对。
func (c *client) pair(ticket string) error {
	dk := make([]byte, 32)
	if _, err := rand.Read(dk); err != nil {
		return err
	}
	c.deviceKey = dk
	kid := make([]byte, 8)
	rand.Read(kid)
	c.keyID = hex.EncodeToString(kid)

	plain, _ := json.Marshal(map[string]any{
		"deviceKey": base64.RawURLEncoding.EncodeToString(dk),
		"keyId":     c.keyID,
		"device": map[string]string{
			"name": "probe", "platform": "linux", "appVersion": "dev",
		},
	})

	ticketRaw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return fmt.Errorf("票据不是合法 base64url: %w", err)
	}
	// 实例号未知时先探一次（qr 载荷里带）
	if c.instanceID == "" {
		if id, err := c.probeInstance(); err == nil {
			c.instanceID = id
		}
	}
	if c.instanceID == "" {
		return fmt.Errorf("未知实例号：用 -instance 指定，或让宿主提供 /api/relay/pairing")
	}
	pairKey := aihub.DerivePairKey(ticketRaw, c.instanceID)
	sealed, err := aihub.Seal(pairKey, plain, aihub.PairAAD(c.instanceID), nil)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{
		"instanceId": c.instanceID,
		"sealed":     base64.StdEncoding.EncodeToString(sealed),
	})
	resp, err := http.Post(c.addr+aihub.APIBase+"pair", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("配对返回 %d: %s", resp.StatusCode, raw)
	}
	var outer struct {
		OK     bool   `json:"ok"`
		Sealed string `json:"sealed"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return fmt.Errorf("回包解析失败: %w (%s)", err, raw)
	}
	sealedResp, err := base64.StdEncoding.DecodeString(outer.Sealed)
	if err != nil {
		return err
	}
	plainResp, err := aihub.Open(pairKey, sealedResp, aihub.PairAAD(c.instanceID))
	if err != nil {
		return fmt.Errorf("回包解密失败: %w", err)
	}
	var payload struct {
		Token    string `json:"token"`
		DeviceID string `json:"deviceId"`
	}
	if err := json.Unmarshal(plainResp, &payload); err != nil {
		return err
	}
	if payload.Token == "" {
		return fmt.Errorf("回包里没有 token")
	}
	c.token = payload.Token
	c.deviceID = payload.DeviceID
	return nil
}

// probeInstance 尝试从 /api/relay/pairing 取实例号。
func (c *client) probeInstance() (string, error) {
	resp, err := http.Get(c.addr + "/api/relay/pairing")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		InstanceID string `json:"instanceId"`
		QR         struct {
			InstanceID string `json:"instanceId"`
		} `json:"qr"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.InstanceID != "" {
		return out.InstanceID, nil
	}
	return out.QR.InstanceID, nil
}

// call 发一条 v2 请求并解响应。
func (c *client) call(method, path, query string, bodyObj map[string]any) (int, map[string]any, error) {
	keys := aihub.DeriveSessionKeys(c.deviceKey)
	fullPath := aihub.APIBase + strings.TrimPrefix(path, "/")

	var rawBody []byte
	if bodyObj != nil {
		plain, _ := json.Marshal(bodyObj)
		sealed, err := aihub.Seal(keys.Up, plain, aihub.UpAAD(method, fullPath), nil)
		if err != nil {
			return 0, nil, err
		}
		rawBody, _ = json.Marshal(map[string]any{"v": 2, "c": base64.StdEncoding.EncodeToString(sealed)})
	}

	ts := time.Now().UnixMilli()
	nonceRaw := make([]byte, 12)
	rand.Read(nonceRaw)
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	canonical := aihub.CanonicalRequest(method, fullPath, aihub.SignedQuery(query), ts, nonce, rawBody)

	url := c.addr + fullPath
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(rawBody))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dsh-Instance", c.instanceID)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Proto", "2")
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", aihub.Sign(keys.Sig, canonical))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var env struct {
		V int    `json:"v"`
		N string `json:"n"`
		C string `json:"c"`
	}
	var outerMeta map[string]any
	if err := json.Unmarshal(raw, &env); err != nil || env.V != 2 {
		// 列表类响应把 ok/revision/generatedAt 留在明文外层，正文进 env
		var outer map[string]any
		if err := json.Unmarshal(raw, &outer); err == nil {
			outerMeta = outer
			if inner, ok := outer["env"].(map[string]any); ok {
				if nn, ok := inner["n"].(string); ok {
					if cc, ok := inner["c"].(string); ok {
						env = struct {
							V int    `json:"v"`
							N string `json:"n"`
							C string `json:"c"`
						}{V: 2, N: nn, C: cc}
					}
				}
			}
		}
		if env.V != 2 {
			var plain map[string]any
			json.Unmarshal(raw, &plain)
			return resp.StatusCode, plain, nil
		}
	}
	n, err := base64.RawURLEncoding.DecodeString(env.N)
	if err != nil {
		return 0, nil, err
	}
	ct, err := base64.StdEncoding.DecodeString(env.C)
	if err != nil {
		return 0, nil, err
	}
	plain, err := aihub.Open(keys.Down, append(n, ct...), aihub.DownAAD(method, fullPath, ts, nonce))
	if err != nil {
		return 0, nil, fmt.Errorf("响应解密失败: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(plain, &out); err != nil {
		return 0, nil, err
	}
	// 列表类响应的外层元数据（App 会把它们合进内层结果，见 app.js:785554 的
	// ['ok','revision','generatedAt','stale']）；probe 也照同样口径合并，避免误报
	// 「revision 不见」。
	if outerMeta != nil {
		for _, k := range []string{"ok", "revision", "generatedAt", "stale", "unchanged"} {
			if v, ok := outerMeta[k]; ok {
				if _, exists := out[k]; !exists {
					out[k] = v
				}
			}
		}
	}
	return resp.StatusCode, out, nil
}

// stream 订阅一条 SSE 流，逐帧解密并打印。
//
// 用途：不依赖手机就能验证「过程事件」是否真的推出来了。
func (c *client) stream(pathWithQuery string) error {
	if c.token == "" {
		return fmt.Errorf("订阅流需要 -token（或 -load）")
	}
	keys := aihub.DeriveSessionKeys(c.deviceKey)
	fullPath := aihub.APIBase + strings.SplitN(pathWithQuery, "?", 2)[0]
	query := ""
	if i := strings.IndexByte(pathWithQuery, '?'); i > 0 {
		query = pathWithQuery[i+1:]
	}

	ts := time.Now().UnixMilli()
	nonceRaw := make([]byte, 12)
	rand.Read(nonceRaw)
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	canonical := aihub.CanonicalRequest("GET", fullPath, aihub.SignedQuery(query), ts, nonce, nil)

	url := c.addr + fullPath
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	// 协议 v2：DSH 对「带 deviceKey 的凭据 + 没 proto 头」回 e2ee-required，
	// 订阅加密会话的流必须声明 X-Dsh-Proto: 2（响应头也会回 2）。
	req.Header.Set("X-Dsh-Proto", "2")
	req.Header.Set("X-Dsh-Instance", c.instanceID)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", aihub.Sign(keys.Sig, canonical))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
	}
	if os.Getenv("PROBE_HEADERS") != "" {
		fmt.Fprintln(os.Stderr, "--- SSE 响应头 ---")
		for k, vs := range resp.Header {
			for _, v := range vs {
				fmt.Fprintf(os.Stderr, "  %s: %s\n", k, v)
			}
		}
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("不是 SSE（content-type=%s）: %s", ct, body)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	seq := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" {
			continue
		}
		var env struct {
			V int    `json:"v"`
			N string `json:"n"`
			C string `json:"c"`
		}
		payload := raw
		if err := json.Unmarshal([]byte(raw), &env); err == nil && env.V == 2 {
			n, err := base64.RawURLEncoding.DecodeString(env.N)
			if err != nil {
				continue
			}
			ctb, err := base64.StdEncoding.DecodeString(env.C)
			if err != nil {
				continue
			}
			seq++
			plain, err := aihub.Open(keys.Down, append(n, ctb...), aihub.SSEAAD(fullPath, ts, nonce, seq))
			if err != nil {
				fmt.Printf("[帧 %d] 解密失败: %v\n", seq, err)
				continue
			}
			payload = string(plain)
		}
		fmt.Println(payload)
	}
	return sc.Err()
}
