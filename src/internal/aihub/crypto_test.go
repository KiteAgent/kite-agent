package aihub

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// vectors 对应 dsh-mobile-plugin/test/e2ee-vectors.json。
// 注意编码陷阱（契约 §3）：向量里的密文与 ticket/deviceKey 都是 **hex**，
// 而线上传输用 base64 / base64url。
type vectors struct {
	Note   string `json:"note"`
	Proto  int    `json:"proto"`
	Inputs struct {
		Ticket        string `json:"ticket"`
		DeviceKey     string `json:"deviceKey"`
		InstanceID    string `json:"instanceId"`
		PairNonce     string `json:"pairNonce"`
		BodyNonce     string `json:"bodyNonce"`
		DownNonce     string `json:"downNonce"`
		ParamsNonce   string `json:"paramsNonce"`
		PairPlain     string `json:"pairPlain"`
		BodyPlain     string `json:"bodyPlain"`
		ResponsePlain string `json:"responsePlain"`
		ParamsPlain   string `json:"paramsPlain"`
		RequestMethod string `json:"requestMethod"`
		RequestPath   string `json:"requestPath"`
		RequestQuery  string `json:"requestQuery"`
		RequestTs     int64  `json:"requestTs"`
	} `json:"inputs"`
	Expect struct {
		PairKey      string `json:"pairKey"`
		KeyUp        string `json:"keyUp"`
		KeyDown      string `json:"keyDown"`
		KeySig       string `json:"keySig"`
		PairSealed   string `json:"pairSealed"`
		UpSealed     string `json:"upSealed"`
		DownSealed   string `json:"downSealed"`
		ParamsSealed string `json:"paramsSealed"`
		Canonical    string `json:"canonical"`
		Signature    string `json:"signature"`
	} `json:"expect"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/e2ee-vectors.json")
	if err != nil {
		t.Fatalf("读测试向量失败: %v", err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("解析测试向量失败: %v", err)
	}
	return v
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex 解码失败 %q: %v", s, err)
	}
	return b
}

// TestDerivePairKey 校验 §1.3 配对密钥派生。
func TestDerivePairKey(t *testing.T) {
	v := loadVectors(t)
	ticket := mustHex(t, v.Inputs.Ticket)

	got := hex.EncodeToString(DerivePairKey(ticket, v.Inputs.InstanceID))
	if got != v.Expect.PairKey {
		t.Fatalf("pairKey 不符\n 期望 %s\n 实得 %s", v.Expect.PairKey, got)
	}
}

// TestDeriveSessionKeys 校验 §2.3 会话密钥派生（up/down/sig 三把）。
func TestDeriveSessionKeys(t *testing.T) {
	v := loadVectors(t)
	deviceKey := mustHex(t, v.Inputs.DeviceKey)

	keys := DeriveSessionKeys(deviceKey)
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{"up", keys.Up, v.Expect.KeyUp},
		{"down", keys.Down, v.Expect.KeyDown},
		{"sig", keys.Sig, v.Expect.KeySig},
	}
	for _, c := range cases {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("key%s 不符\n 期望 %s\n 实得 %s", c.name, c.want, got)
		}
	}
}

// TestPairSealed 校验 §1.4/§1.5 配对信封（AES-256-GCM + AAD pair|v2|<instanceId>）。
func TestPairSealed(t *testing.T) {
	v := loadVectors(t)
	pairKey := DerivePairKey(mustHex(t, v.Inputs.Ticket), v.Inputs.InstanceID)

	got, err := Seal(pairKey, []byte(v.Inputs.PairPlain), PairAAD(v.Inputs.InstanceID), mustHex(t, v.Inputs.PairNonce))
	if err != nil {
		t.Fatalf("封装失败: %v", err)
	}
	if hexed := hex.EncodeToString(got); hexed != v.Expect.PairSealed {
		t.Fatalf("pairSealed 不符\n 期望 %s\n 实得 %s", v.Expect.PairSealed, hexed)
	}

	// 回解：必须能还原明文（自洽性）
	back, err := Open(pairKey, got, PairAAD(v.Inputs.InstanceID))
	if err != nil {
		t.Fatalf("解封失败: %v", err)
	}
	if string(back) != v.Inputs.PairPlain {
		t.Fatalf("解封明文不符\n 期望 %s\n 实得 %s", v.Inputs.PairPlain, string(back))
	}
}

// TestUpSealed 校验请求信封（AAD v2|up|<METHOD>|<PATH>）。
func TestUpSealed(t *testing.T) {
	v := loadVectors(t)
	keys := DeriveSessionKeys(mustHex(t, v.Inputs.DeviceKey))

	got, err := Seal(keys.Up, []byte(v.Inputs.BodyPlain),
		UpAAD(v.Inputs.RequestMethod, v.Inputs.RequestPath), mustHex(t, v.Inputs.BodyNonce))
	if err != nil {
		t.Fatalf("封装失败: %v", err)
	}
	if hexed := hex.EncodeToString(got); hexed != v.Expect.UpSealed {
		t.Fatalf("upSealed 不符\n 期望 %s\n 实得 %s", v.Expect.UpSealed, hexed)
	}
}

// TestDownSealed 校验响应信封（AAD 绑定请求的 ts 与 nonce）。
func TestDownSealed(t *testing.T) {
	v := loadVectors(t)
	keys := DeriveSessionKeys(mustHex(t, v.Inputs.DeviceKey))
	nonce := EncodeNonceHeader(mustHex(t, v.Inputs.BodyNonce))

	got, err := Seal(keys.Down, []byte(v.Inputs.ResponsePlain),
		DownAAD(v.Inputs.RequestMethod, v.Inputs.RequestPath, v.Inputs.RequestTs, nonce),
		mustHex(t, v.Inputs.DownNonce))
	if err != nil {
		t.Fatalf("封装失败: %v", err)
	}
	if hexed := hex.EncodeToString(got); hexed != v.Expect.DownSealed {
		t.Fatalf("downSealed 不符\n 期望 %s\n 实得 %s", v.Expect.DownSealed, hexed)
	}
}

// TestParamsSealed 校验私密查询参数信封（AAD v2|params|<ts>|<nonce>）。
func TestParamsSealed(t *testing.T) {
	v := loadVectors(t)
	keys := DeriveSessionKeys(mustHex(t, v.Inputs.DeviceKey))
	nonce := EncodeNonceHeader(mustHex(t, v.Inputs.BodyNonce))

	got, err := Seal(keys.Up, []byte(v.Inputs.ParamsPlain),
		ParamsAAD(v.Inputs.RequestTs, nonce), mustHex(t, v.Inputs.ParamsNonce))
	if err != nil {
		t.Fatalf("封装失败: %v", err)
	}
	if hexed := hex.EncodeToString(got); hexed != v.Expect.ParamsSealed {
		t.Fatalf("paramsSealed 不符\n 期望 %s\n 实得 %s", v.Expect.ParamsSealed, hexed)
	}
}

// TestCanonicalAndSignature 校验规范串与签名（契约 §2.3）。
// 签名对象是**线上请求体字节**，即紧凑 JSON 信封（见 RequestBody）。
func TestCanonicalAndSignature(t *testing.T) {
	v := loadVectors(t)
	keys := DeriveSessionKeys(mustHex(t, v.Inputs.DeviceKey))
	nonce := EncodeNonceHeader(mustHex(t, v.Inputs.BodyNonce))
	body := RequestBody(mustHex(t, v.Expect.UpSealed))

	got := CanonicalRequest(v.Inputs.RequestMethod, v.Inputs.RequestPath,
		v.Inputs.RequestQuery, v.Inputs.RequestTs, nonce, body)
	if got != v.Expect.Canonical {
		t.Fatalf("规范串不符\n 期望 %q\n 实得 %q", v.Expect.Canonical, got)
	}

	if sig := Sign(keys.Sig, got); sig != v.Expect.Signature {
		t.Fatalf("签名不符\n 期望 %s\n 实得 %s", v.Expect.Signature, sig)
	}
}

// TestRequestBodyShape 锁定请求体的线上形状（紧凑 JSON，无空格）。
// 官方向量的 canonical 已证明：带空格的 {"v": 2, "c": "..."} 会算出错的签名。
func TestRequestBodyShape(t *testing.T) {
	sealed := []byte{1, 2, 3}
	got := string(RequestBody(sealed))
	want := `{"v":2,"c":"AQID"}`
	if got != want {
		t.Fatalf("请求体形状不符\n 期望 %s\n 实得 %s", want, got)
	}
}

// TestOpenRejectsTampering 校验认证失败必须整条失败（契约 §1.5，不允许半截明文）。
func TestOpenRejectsTampering(t *testing.T) {
	v := loadVectors(t)
	pairKey := DerivePairKey(mustHex(t, v.Inputs.Ticket), v.Inputs.InstanceID)
	sealed := mustHex(t, v.Expect.PairSealed)

	// 篡改一个字节
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff

	if _, err := Open(pairKey, tampered, PairAAD(v.Inputs.InstanceID)); err == nil {
		t.Fatal("篡改后仍然解封成功，认证形同虚设")
	}

	// 长度不足
	if _, err := Open(pairKey, []byte{1, 2, 3}, PairAAD(v.Inputs.InstanceID)); err == nil {
		t.Fatal("过短密文应当被拒")
	}
}

// TestSealedBase64RoundTrip 校验线上 base64 编解码（契约 §1.5）。
func TestSealedBase64RoundTrip(t *testing.T) {
	v := loadVectors(t)
	want := mustHex(t, v.Expect.UpSealed)

	encoded := EncodeSealed(want)
	// base64 与 hex 不同——这正是文档警告的"最常见翻车点"
	if encoded == hex.EncodeToString(want) {
		t.Fatal("base64 编码结果与 hex 相同，说明编码实现有误")
	}
	back, err := DecodeSealed(encoded)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if hex.EncodeToString(back) != v.Expect.UpSealed {
		t.Fatal("base64 往返后字节不一致")
	}
	// 确认标准 base64 含填充位（43 字符的 base64url 与 44 字符的标准 base64 形状不同）
	if len(encoded)%4 != 0 {
		t.Fatalf("标准 base64 长度应为 4 的倍数，实为 %d", len(encoded))
	}
	_ = base64.StdEncoding
}
