package aihub

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kite-agent/internal/command"
)

// testAgent 是 AgentAPI 的最小实现，用于端到端测试。
type testAgent struct {
	sessions []map[string]any
	sent     []string
}

func (a *testAgent) Status() (map[string]any, error) {
	return map[string]any{"ready": true, "model": "test-model", "tools": 10}, nil
}
func (a *testAgent) ListSessions() ([]map[string]any, error) {
	if a.sessions == nil {
		a.sessions = []map[string]any{{"id": "s1", "title": "示例会话", "turns": 3}}
	}
	return a.sessions, nil
}
func (a *testAgent) CreateSession(_, _ string) (string, error) { return "new-session", nil }
func (a *testAgent) SendPrompt(id, text string) (string, error) {
	a.sent = append(a.sent, id+":"+text)
	return "已收到：" + text, nil
}
func (a *testAgent) SendPromptWithImages(id, text string, _ []string) (string, error) {
	return a.SendPrompt(id, text)
}
func (a *testAgent) SteerPrompt(string, string) error             { return nil }
func (a *testAgent) QueuePrompt(string, string) error             { return nil }
func (a *testAgent) Interrupt(string) (string, error)             { return "", nil }
func (a *testAgent) SetSessionModel(string, string, string) error { return nil }
func (a *testAgent) DeleteSession(string) error                   { return nil }
func (a *testAgent) IsRunning(string) bool                        { return false }
func (a *testAgent) SessionStats(string) (map[string]any, error) {
	return map[string]any{"turns": 3, "steps": 7, "tokens": 1234}, nil
}

// newTestServer 造一个带凭据库的测试宿主。
func newTestServer(t *testing.T) (*Server, *testAgent) {
	t.Helper()
	creds, err := OpenCredentialStore(t.TempDir() + "/creds.json")
	if err != nil {
		t.Fatalf("打开凭据库失败: %v", err)
	}
	agent := &testAgent{}
	srv, err := NewServer("a1b2c3d4", creds, WithAgent(agent))
	if err != nil {
		t.Fatalf("创建宿主失败: %v", err)
	}
	return srv, agent
}

// testClient 模拟手机端：配对、签发请求、解响应。
type testClient struct {
	t          *testing.T
	srv        *Server
	http       *http.Client
	base       string
	instanceID string
	pairKey    []byte
	deviceKey  []byte
	keyID      string
	token      string
}

func newTestClient(t *testing.T, srv *Server) *testClient {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testClient{t: t, srv: srv, http: ts.Client(), base: ts.URL, instanceID: srv.InstanceID}
}

// pair 执行一次完整配对，落盘 token 与密钥材料。
func (c *testClient) pair() {
	c.t.Helper()
	// 造设备密钥材料
	deviceKeyRaw := make([]byte, 32)
	if _, err := rand.Read(deviceKeyRaw); err != nil {
		c.t.Fatal(err)
	}
	c.deviceKey = deviceKeyRaw
	keyIDBytes := make([]byte, 8)
	rand.Read(keyIDBytes)
	c.keyID = hex.EncodeToString(keyIDBytes)

	deviceKeyB64 := base64.RawURLEncoding.EncodeToString(deviceKeyRaw)
	pairPlain, _ := json.Marshal(map[string]any{
		"deviceKey": deviceKeyB64,
		"keyId":     c.keyID,
		"device":    map[string]string{"name": "iPhone", "platform": "ios"},
	})

	ticket := c.srv.Ticket()
	ticketRaw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		c.t.Fatalf("票据解码失败: %v", err)
	}
	c.pairKey = DerivePairKey(ticketRaw, c.instanceID)
	sealed, err := Seal(c.pairKey, pairPlain, PairAAD(c.instanceID), nil)
	if err != nil {
		c.t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"instanceId": c.instanceID,
		"sealed":     base64.StdEncoding.EncodeToString(sealed),
	})
	resp, err := c.http.Post(c.base+APIBase+"pair", "application/json", bytes.NewReader(body))
	if err != nil {
		c.t.Fatalf("配对请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		c.t.Fatalf("配对返回 %d: %s", resp.StatusCode, raw)
	}
	var outer struct {
		OK     bool   `json:"ok"`
		Proto  int    `json:"proto"`
		Sealed string `json:"sealed"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&outer); err != nil {
		c.t.Fatalf("解析配对回包失败: %v", err)
	}
	if !outer.OK || outer.Proto != 2 {
		c.t.Fatalf("配对回包异常: %+v", outer)
	}
	sealedResp, err := base64.StdEncoding.DecodeString(outer.Sealed)
	if err != nil {
		c.t.Fatal(err)
	}
	plainResp, err := Open(c.pairKey, sealedResp, PairAAD(c.instanceID))
	if err != nil {
		c.t.Fatalf("回包解密失败（说明回包没加密或 AAD 不对）: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(plainResp, &payload); err != nil {
		c.t.Fatal(err)
	}
	tok, _ := payload["token"].(string)
	if tok == "" {
		c.t.Fatalf("回包里没有 token: %s", plainResp)
	}
	c.token = tok
}

// call 发一条 v2 请求并解开响应。query 形如 "fresh=1"（不含 ?）。
func (c *testClient) call(method, path, query string, bodyObj map[string]any) (int, map[string]any) {
	c.t.Helper()
	if c.token == "" {
		c.t.Fatal("尚未配对")
	}
	keys := DeriveSessionKeys(c.deviceKey)

	fullPath := APIBase + path
	var rawBody []byte
	if bodyObj != nil {
		plain, _ := json.Marshal(bodyObj)
		sealed, err := Seal(keys.Up, plain, UpAAD(method, fullPath), nil)
		if err != nil {
			c.t.Fatal(err)
		}
		rawBody, _ = json.Marshal(map[string]any{"v": 2, "c": base64.StdEncoding.EncodeToString(sealed)})
	}

	ts := time.Now().UnixMilli()
	nonceBytes := make([]byte, 12)
	rand.Read(nonceBytes)
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)

	canonical := CanonicalRequest(method, fullPath, SignedQuery(query), ts, nonce, rawBody)
	sig := Sign(keys.Sig, canonical)

	url := c.base + fullPath
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(rawBody))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dsh-Instance", c.instanceID)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Proto", "2")
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", sig)

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)

	var envelope struct {
		V int    `json:"v"`
		N string `json:"n"`
		C string `json:"c"`
	}
	if err := json.Unmarshal(rawResp, &envelope); err != nil || envelope.V != 2 {
		// 明文错误响应（401/403/503 或信封错误）
		var plain map[string]any
		json.Unmarshal(rawResp, &plain)
		return resp.StatusCode, plain
	}
	nonceRaw, err := base64.RawURLEncoding.DecodeString(envelope.N)
	if err != nil {
		c.t.Fatalf("n 解码失败: %v", err)
	}
	ct, err := base64.StdEncoding.DecodeString(envelope.C)
	if err != nil {
		c.t.Fatalf("c 解码失败: %v", err)
	}
	aad := DownAAD(method, fullPath, ts, nonce)
	plain, err := Open(keys.Down, append(nonceRaw, ct...), aad)
	if err != nil {
		c.t.Fatalf("响应解密失败（AAD=%s）: %v", aad, err)
	}
	var out map[string]any
	if err := json.Unmarshal(plain, &out); err != nil {
		c.t.Fatalf("响应明文不是 JSON: %s", plain)
	}
	return resp.StatusCode, out
}

// ── 测试 ──

// TestPairingEndToEnd 校验配对 → 凭据 → 状态查询全链路。
func TestPairingEndToEnd(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	if c.token == "" {
		t.Fatal("配对后应拿到 token")
	}
	// 凭据格式：<instanceId>.<exp秒>.<random>
	parts := bytes.Split([]byte(c.token), []byte("."))
	if len(parts) != 3 {
		t.Fatalf("凭据格式应为三段，实得 %q", c.token)
	}
	if string(parts[0]) != srv.InstanceID {
		t.Fatalf("凭据首段应为实例号，实得 %q", parts[0])
	}
	// 库里只存哈希
	rec := srv.Credentials.Lookup(c.token, srv.InstanceID)
	if rec == nil {
		t.Fatal("配对后应能在库里查到记录")
	}
	if rec.Hash == c.token {
		t.Fatal("库里不应存明文凭据")
	}
	if rec.DeviceKey != base64.RawURLEncoding.EncodeToString(c.deviceKey) {
		t.Fatal("凭据应保存 deviceKey（验签要用）")
	}
}

// TestStatusRoundTrip 校验带信封的状态查询能往返。
func TestStatusRoundTrip(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	status, body := c.call("GET", "status", "", nil)
	if status != 200 {
		t.Fatalf("status 应返回 200，实得 %d: %+v", status, body)
	}
	if body["ok"] != true {
		t.Fatalf("status 应 ok=true: %+v", body)
	}
	if body["instanceId"] != srv.InstanceID {
		t.Fatalf("instanceId 不符: %+v", body["instanceId"])
	}
}

// TestSessionsListEnvelope 校验列表响应走「外层留元数据」形状。
func TestSessionsListEnvelope(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	// 直接用原始请求验证外层形状（call 会把 env 解掉）
	keys := DeriveSessionKeys(c.deviceKey)
	fullPath := APIBase + "sessions"
	ts := time.Now().UnixMilli()
	nonceRaw := make([]byte, 12)
	rand.Read(nonceRaw)
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	canonical := CanonicalRequest("GET", fullPath, "", ts, nonce, nil)
	req, _ := http.NewRequest("GET", c.base+fullPath, nil)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", Sign(keys.Sig, canonical))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var outer map[string]any
	if err := json.Unmarshal(raw, &outer); err != nil {
		t.Fatalf("响应不是 JSON: %s", raw)
	}
	// 列表类响应：ok/revision/generatedAt 在明文外层，正文在 env
	if outer["ok"] != true {
		t.Fatalf("外层应有 ok=true: %s", raw)
	}
	if _, ok := outer["revision"]; !ok {
		t.Fatalf("外层应有 revision（中转镜像要读）: %s", raw)
	}
	envObj, ok := outer["env"].(map[string]any)
	if !ok {
		t.Fatalf("正文应在 env 里: %s", raw)
	}
	// 解开 env 应能看到 sessions
	n, _ := base64.RawURLEncoding.DecodeString(envObj["n"].(string))
	ct, _ := base64.StdEncoding.DecodeString(envObj["c"].(string))
	plain, err := Open(keys.Down, append(n, ct...), DownAAD("GET", fullPath, ts, nonce))
	if err != nil {
		t.Fatalf("env 解密失败: %v", err)
	}
	var inner map[string]any
	json.Unmarshal(plain, &inner)
	// 响应外层键是 items（DSH 的真实形状），不是 sessions
	if _, ok := inner["items"]; !ok {
		t.Fatalf("正文里应有 items: %s", plain)
	}
	// 正文不应再重复 ok/revision（那三格已提到外层）
	if _, dup := inner["ok"]; dup {
		t.Fatal("正文不应重复 ok")
	}
}

// TestAuthRejected 校验无凭据 / 坏凭据的明文 401。
func TestAuthRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 完全没凭据
	resp, err := http.Get(ts.URL + APIBase + "status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 401 {
		t.Fatalf("无凭据应 401，实得 %d", resp.StatusCode)
	}
	// 错误响应必须明文可读（不能是信封）
	var plain map[string]any
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatalf("401 应是明文 JSON: %s", raw)
	}
	if _, isEnvelope := plain["v"]; isEnvelope {
		t.Fatal("401 不应是信封形状")
	}

	// 坏凭据
	req, _ := http.NewRequest("GET", ts.URL+APIBase+"status", nil)
	req.Header.Set("X-Dsh-Device-Credential", srv.InstanceID+".9999999999.abc")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Fatalf("坏凭据应 401，实得 %d", resp2.StatusCode)
	}
}

// TestTamperedSignatureRejected 校验改一个字节就验签失败。
func TestTamperedSignatureRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	keys := DeriveSessionKeys(c.deviceKey)
	fullPath := APIBase + "sessions"
	ts := time.Now().UnixMilli()
	nonce := base64.RawURLEncoding.EncodeToString([]byte("0123456789ab"))
	canonical := CanonicalRequest("GET", fullPath, "", ts, nonce, nil)
	sig := Sign(keys.Sig, canonical)
	// 篡改签名
	sig = sig[:len(sig)-2] + "AA"

	req, _ := http.NewRequest("GET", c.base+fullPath, nil)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", sig)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("坏签名应 400，实得 %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	var plain map[string]any
	json.Unmarshal(raw, &plain)
	if !bytes.Contains(raw, []byte("e2ee-bad-signature")) {
		t.Fatalf("应回 e2ee-bad-signature: %s", raw)
	}
}

// TestClockSkewRejected 校验时钟偏差超限被拒且带 serverTime。
func TestClockSkewRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	keys := DeriveSessionKeys(c.deviceKey)
	fullPath := APIBase + "sessions"
	oldTS := time.Now().Add(-10 * time.Minute).UnixMilli()
	nonce := base64.RawURLEncoding.EncodeToString([]byte("0123456789ab"))
	canonical := CanonicalRequest("GET", fullPath, "", oldTS, nonce, nil)

	req, _ := http.NewRequest("GET", c.base+fullPath, nil)
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", oldTS))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", Sign(keys.Sig, canonical))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("时钟偏差应 400，实得 %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(raw, []byte("e2ee-clock-skew")) {
		t.Fatalf("应回 e2ee-clock-skew: %s", raw)
	}
	if !bytes.Contains(raw, []byte("serverTime")) {
		t.Fatalf("应带 serverTime 供校准: %s", raw)
	}
}

// TestReplayRejected 校验同一 nonce 重放被拒（GET 除外）。
func TestReplayRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	keys := DeriveSessionKeys(c.deviceKey)
	fullPath := APIBase + "session/new"
	bodyPlain, _ := json.Marshal(map[string]any{"model": "m"})
	sealed, _ := Seal(keys.Up, bodyPlain, UpAAD("POST", fullPath), nil)
	rawBody, _ := json.Marshal(map[string]any{"v": 2, "c": base64.StdEncoding.EncodeToString(sealed)})

	ts := time.Now().UnixMilli()
	nonce := base64.RawURLEncoding.EncodeToString([]byte("0123456789ab"))
	canonical := CanonicalRequest("POST", fullPath, "", ts, nonce, rawBody)
	sig := Sign(keys.Sig, canonical)

	send := func() int {
		req, _ := http.NewRequest("POST", c.base+fullPath, bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dsh-Device-Credential", c.token)
		req.Header.Set("X-Dsh-Key-Id", c.keyID)
		req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
		req.Header.Set("X-Dsh-Nonce", nonce)
		req.Header.Set("X-Dsh-Sig", sig)
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if code := send(); code != 200 {
		t.Fatalf("首次应成功，实得 %d", code)
	}
	code := send()
	if code != 409 {
		t.Fatalf("重放应 409，实得 %d", code)
	}
}

// TestNotImplementedIsExplicit 校验未实现端点回 not-implemented 而不是 404。
func TestNotImplementedIsExplicit(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	// 用一个确实未实现的端点（session/search 仍在未实现清单里）
	_, body := c.call("POST", "session/search", "", map[string]any{"sessionId": "s1"})
	if body["ok"] != false {
		t.Fatalf("应 ok=false: %+v", body)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != "not-implemented" {
		t.Fatalf("应回 not-implemented，实得 %+v", errObj)
	}
}

// TestTicketRotation 校验配对成功后票据被换掉（旧二维码失效）。
func TestTicketRotation(t *testing.T) {
	srv, _ := newTestServer(t)
	before := srv.Ticket()
	c := newTestClient(t, srv)
	c.pair()
	after := srv.Ticket()
	if before == after {
		t.Fatal("配对成功后票据应被换掉")
	}
}

// TestPairingDenyPolicy 校验 deny 策略拒绝配对。
func TestPairingDenyPolicy(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.SetPairingPolicy(PairingPolicyDeny)

	// 手工配对，期望 401
	deviceKeyRaw := make([]byte, 32)
	rand.Read(deviceKeyRaw)
	keyIDBytes := make([]byte, 8)
	rand.Read(keyIDBytes)
	pairPlain, _ := json.Marshal(map[string]any{
		"deviceKey": base64.RawURLEncoding.EncodeToString(deviceKeyRaw),
		"keyId":     hex.EncodeToString(keyIDBytes),
	})
	ticketRaw, _ := base64.RawURLEncoding.DecodeString(srv.Ticket())
	pairKey := DerivePairKey(ticketRaw, srv.InstanceID)
	sealed, _ := Seal(pairKey, pairPlain, PairAAD(srv.InstanceID), nil)
	body, _ := json.Marshal(map[string]any{"sealed": base64.StdEncoding.EncodeToString(sealed)})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Post(ts.URL+APIBase+"pair", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("deny 策略应 401，实得 %d", resp.StatusCode)
	}
}

// TestRevokedCredentialRejected 校验吊销后凭据立即失效。
func TestRevokedCredentialRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	// 先能用
	if status, _ := c.call("GET", "status", "", nil); status != 200 {
		t.Fatalf("吊销前应可用，实得 %d", status)
	}
	// 吊销
	rec := srv.Credentials.Lookup(c.token, srv.InstanceID)
	if rec == nil {
		t.Fatal("找不到凭据记录")
	}
	if _, err := srv.Credentials.RevokeByDevice(rec.DeviceID); err != nil {
		t.Fatal(err)
	}
	// 再用应 401，且 reason 是 revoked
	status, body := c.call("GET", "status", "", nil)
	if status != 401 {
		t.Fatalf("吊销后应 401，实得 %d", status)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != AuthRevoked {
		t.Fatalf("应回 %s，实得 %+v", AuthRevoked, errObj)
	}
}

// TestEnvelopeTamperBody 校验改密文一个字节就解不开。
func TestEnvelopeTamperBody(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	keys := DeriveSessionKeys(c.deviceKey)
	fullPath := APIBase + "session/new"
	bodyPlain, _ := json.Marshal(map[string]any{"model": "m"})
	sealed, _ := Seal(keys.Up, bodyPlain, UpAAD("POST", fullPath), nil)
	sealed[len(sealed)-1] ^= 0xff // 篡改 tag
	rawBody, _ := json.Marshal(map[string]any{"v": 2, "c": base64.StdEncoding.EncodeToString(sealed)})

	ts := time.Now().UnixMilli()
	nonce := base64.RawURLEncoding.EncodeToString([]byte("0123456789ab"))
	canonical := CanonicalRequest("POST", fullPath, "", ts, nonce, rawBody)

	req, _ := http.NewRequest("POST", c.base+fullPath, bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dsh-Device-Credential", c.token)
	req.Header.Set("X-Dsh-Key-Id", c.keyID)
	req.Header.Set("X-Dsh-Ts", fmt.Sprintf("%d", ts))
	req.Header.Set("X-Dsh-Nonce", nonce)
	req.Header.Set("X-Dsh-Sig", Sign(keys.Sig, canonical))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("篡改密文应 400，实得 %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(raw, []byte("e2ee-decrypt-failed")) {
		t.Fatalf("应回 e2ee-decrypt-failed: %s", raw)
	}
}

// TestCommandsCatalog 校验命令目录的形状（App 输入法依赖它）。
func TestCommandsCatalog(t *testing.T) {
	srv, _ := newTestServer(t)
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "model", Description: "切换模型", Hint: "id", Run: func(*command.Context, string) (string, error) {
		return "ok", nil
	}})
	reg.Register(&command.Command{Name: "help", Description: "帮助", Run: func(*command.Context, string) (string, error) {
		return "帮助文本", nil
	}})
	srv.Commands = reg
	srv.CommandContext = func() *command.Context { return &command.Context{WorkDir: "/tmp"} }

	c := newTestClient(t, srv)
	c.pair()

	status, body := c.call("GET", "commands", "", nil)
	if status != 200 || body["ok"] != true {
		t.Fatalf("commands 应成功: %+v", body)
	}
	items, ok := body["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("应有 2 条命令，实得 %+v", body["items"])
	}
	first := items[0].(map[string]any)
	if first["name"] != "model" || first["description"] != "切换模型" {
		t.Fatalf("命令项形状不对: %+v", first)
	}
	input, _ := first["input"].(map[string]any)
	if input["hint"] != "id" {
		t.Fatalf("hint 应保留: %+v", first)
	}
}

// TestSlashCommandDispatched 校验 / 开头的消息走命令而不发给模型。
func TestSlashCommandDispatched(t *testing.T) {
	srv, agent := newTestServer(t)
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "status", Description: "状态", Run: func(*command.Context, string) (string, error) {
		return "这是命令输出", nil
	}})
	srv.Commands = reg
	srv.CommandContext = func() *command.Context { return &command.Context{} }

	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{"sessionId": "s1", "content": "/status"})
	if body["handledAs"] != "command" {
		t.Fatalf("应标注 handledAs=command: %+v", body)
	}
	if body["commandResult"] != "success" {
		t.Fatalf("commandResult 应为 success: %+v", body)
	}
	if body["text"] != "这是命令输出" {
		t.Fatalf("应返回命令输出: %+v", body)
	}
	// 关键：命令不发给模型
	if len(agent.sent) != 0 {
		t.Fatalf("命令不应发给模型，实得 %v", agent.sent)
	}
}

// TestSlashCommandError 校验命令失败时 commandResult=error。
func TestSlashCommandError(t *testing.T) {
	srv, _ := newTestServer(t)
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "boom", Description: "炸", Run: func(*command.Context, string) (string, error) {
		return "", fmt.Errorf("故意失败")
	}})
	srv.Commands = reg
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{"sessionId": "s1", "content": "/boom"})
	if body["commandResult"] != "error" {
		t.Fatalf("应 commandResult=error: %+v", body)
	}
	if !strings.Contains(body["text"].(string), "故意失败") {
		t.Fatalf("应回错误信息: %+v", body)
	}
}

// TestSlashUnknownCommand 校验未知命令不给模型。
func TestSlashUnknownCommand(t *testing.T) {
	srv, agent := newTestServer(t)
	srv.Commands = command.NewRegistry()
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{"sessionId": "s1", "content": "/nope"})
	if body["handledAs"] != "command" || body["commandResult"] != "error" {
		t.Fatalf("未知命令应作为命令错误返回: %+v", body)
	}
	if len(agent.sent) != 0 {
		t.Fatalf("未知命令也不应发给模型: %v", agent.sent)
	}
}

// TestAtReferenceExpanded 校验 @ 引用被展开后发给模型。
func TestAtReferenceExpanded(t *testing.T) {
	srv, agent := newTestServer(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "note.txt"), []byte("关键内容ABC"), 0o644)
	srv.WorkDir = dir

	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{"sessionId": "s1", "content": "读一下 @note.txt"})
	// 发送已改为异步（立即返回 accepted），等后台回合落地
	for i := 0; i < 50 && len(agent.sent) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if len(agent.sent) != 1 {
		t.Fatalf("应发给模型一次，实得 %v", agent.sent)
	}
	if !strings.Contains(agent.sent[0], "关键内容ABC") {
		t.Fatalf("@ 引用应展开成文件内容，实得 %q", agent.sent[0])
	}
	refs, _ := body["referenced"].([]any)
	if len(refs) != 1 || refs[0] != "note.txt" {
		t.Fatalf("应回传展开的引用列表: %+v", body)
	}
}

// TestFileReferencesEndpoint 校验文件候选端点。
func TestFileReferencesEndpoint(t *testing.T) {
	srv, _ := newTestServer(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "alpha.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "beta.md"), []byte("y"), 0o644)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	srv.WorkDir = dir

	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("GET", "file-references", "query=alpha", nil)
	if body["ok"] != true {
		t.Fatalf("应 ok: %+v", body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("query=alpha 应命中 1 项，实得 %+v", body["items"])
	}
	item := items[0].(map[string]any)
	if item["path"] != "alpha.go" || item["kind"] != "file" {
		t.Fatalf("候选形状不对: %+v", item)
	}
}

// TestFileReferencesRejectsLongQuery 校验超长 query 被拒。
func TestFileReferencesRejectsLongQuery(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.WorkDir = t.TempDir()
	c := newTestClient(t, srv)
	c.pair()

	status, body := c.call("GET", "file-references", "query="+strings.Repeat("x", 300), nil)
	if status != 400 {
		t.Fatalf("超长 query 应 400，实得 %d", status)
	}
	if body["ok"] != false {
		t.Fatalf("应 ok=false: %+v", body)
	}
}
