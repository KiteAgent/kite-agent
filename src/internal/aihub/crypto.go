// Package aihub 实现 AI-HUB 移动协议（协议 v2）的宿主侧加密原语。
//
// 规范来源：dsh-mobile-plugin/docs/mobile-api-contract.md（协议 v2）
// 校验依据：dsh-mobile-plugin/test/e2ee-vectors.json（跨端测试向量）
//
// 实现要点（契约 §1.3 / §1.5 / §2.3）：
//   - 配对密钥：HKDF-SHA256(ticket, salt=instanceId, info="dsh-pair-v2")
//   - 会话密钥：up/down/sig 三把，HKDF-SHA256(deviceKey, salt=空, info="dsh-v2|<名>")
//   - 密文形状：nonce(12) || 密文 || tag(16)
//   - 签名：HMAC-SHA256(sigKey, 规范串)，base64url 无填充
package aihub

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// NonceSize 是 GCM nonce 长度（契约 §1.4：12 字节随机）。
	NonceSize = 12
	// TagSize 是 GCM tag 长度（契约 §1.4：16 字节）。
	TagSize = 16
	// KeySize 是 AES-256 密钥长度。
	KeySize = 32

	// InfoPair 是配对密钥的 HKDF info。
	InfoPair = "dsh-pair-v2"
	// InfoUp / InfoDown / InfoSig 是会话密钥的 HKDF info（契约 §2.3）。
	InfoUp   = "dsh-v2|up"
	InfoDown = "dsh-v2|down"
	InfoSig  = "dsh-v2|sig"
)

// ErrInvalidCiphertext 表示密文长度不足或认证失败。
// 契约 §1.5：认证失败必须整条失败，绝不返回半截明文。
var ErrInvalidCiphertext = errors.New("aihub: 密文无效或认证失败")

// hkdfSHA256 按 RFC 5869 派生密钥。
//
// 契约用到两处，salt 分别为 instanceId 与空。空 salt 按 RFC 5869 视作 HashLen 个零字节
// （HMAC 本身会把 key 补零到分组长度，因此与传空切片等价）。
func hkdfSHA256(secret, salt []byte, info string, length int) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	// 第一步：extract
	extract := hmac.New(sha256.New, salt)
	extract.Write(secret)
	prk := extract.Sum(nil)

	// 第二步：expand
	out := make([]byte, 0, length)
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		expand := hmac.New(sha256.New, prk)
		expand.Write(prev)
		expand.Write([]byte(info))
		expand.Write([]byte{counter})
		prev = expand.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

// DerivePairKey 派生配对密钥（契约 §1.3）。
func DerivePairKey(ticket []byte, instanceID string) []byte {
	return hkdfSHA256(ticket, []byte(instanceID), InfoPair, KeySize)
}

// SessionKeys 是配对后从 deviceKey 派生的三把会话密钥。
type SessionKeys struct {
	Up   []byte
	Down []byte
	Sig  []byte
}

// DeriveSessionKeys 派生会话密钥（契约 §2.3）。
// deviceKey 为配对时放入 sealed 的 32 字节密钥。
func DeriveSessionKeys(deviceKey []byte) SessionKeys {
	return SessionKeys{
		Up:   hkdfSHA256(deviceKey, nil, InfoUp, KeySize),
		Down: hkdfSHA256(deviceKey, nil, InfoDown, KeySize),
		Sig:  hkdfSHA256(deviceKey, nil, InfoSig, KeySize),
	}
}

// newGCM 构造 AES-256-GCM。
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aihub: 创建 AES 失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aihub: 创建 GCM 失败: %w", err)
	}
	return gcm, nil
}

// Seal 用给定密钥与 AAD 封装明文，返回 nonce||密文||tag（契约 §1.5）。
// nonce 为 nil 时随机生成。
func Seal(key, plaintext, aad, nonce []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if nonce == nil {
		nonce = make([]byte, NonceSize)
		if _, err := rand.Read(nonce); err != nil {
			return nil, fmt.Errorf("aihub: 生成 nonce 失败: %w", err)
		}
	}
	if len(nonce) != NonceSize {
		return nil, fmt.Errorf("aihub: nonce 长度应为 %d，实为 %d", NonceSize, len(nonce))
	}
	// Seal(dst=nonce, ...) 把 nonce 放在最前面，其后接密文与 tag
	return gcm.Seal(nonce, nonce, plaintext, aad), nil
}

// Open 解封 nonce||密文||tag（契约 §1.5）。
// 认证失败一律返回 ErrInvalidCiphertext，不返回任何明文。
func Open(key, sealed, aad []byte) ([]byte, error) {
	if len(sealed) < NonceSize+TagSize {
		return nil, ErrInvalidCiphertext
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce, ct := sealed[:NonceSize], sealed[NonceSize:]
	plain, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrInvalidCiphertext
	}
	return plain, nil
}

// PairAAD 构造配对阶段的 AAD：pair|v2|<instanceId>（契约 §1.4）。
func PairAAD(instanceID string) []byte {
	return []byte("pair|v2|" + instanceID)
}

// UpAAD 构造请求信封 AAD：v2|up|<METHOD>|<PATH>（契约 §2.3）。
// path 从 /api/mobile/v1/ 起算，method 大写。
func UpAAD(method, path string) []byte {
	return []byte("v2|up|" + strings.ToUpper(method) + "|" + path)
}

// ParamsAAD 构造私密查询参数 AAD：v2|params|<ts>|<nonce>（契约 §2.3）。
func ParamsAAD(ts int64, nonce string) []byte {
	return []byte(fmt.Sprintf("v2|params|%d|%s", ts, nonce))
}

// DownAAD 构造响应信封 AAD：v2|down|<METHOD>|<PATH>|<请求ts>|<请求nonce>（契约 §2.3）。
// 绑定本次请求的 ts 与 nonce，防止把上一个请求的答复塞给这个请求。
func DownAAD(method, path string, ts int64, nonce string) []byte {
	return []byte(fmt.Sprintf("v2|down|%s|%s|%d|%s", strings.ToUpper(method), path, ts, nonce))
}

// CanonicalRequest 构造签名规范串（契约 §2.3）：
//
//	v2 \n METHOD \n PATH \n QUERY \n TS \n NONCE \n HEX(sha256(body))
//
// body 是**线上那串密文请求体字节**（不是明文），即 RequestBody() 的输出。
// 摘要为小写十六进制 64 字符。
func CanonicalRequest(method, path, query string, ts int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf("v2\n%s\n%s\n%s\n%d\n%s\n%s",
		strings.ToUpper(method), path, query, ts, nonce, hex.EncodeToString(sum[:]))
}

// RequestBody 构造线上的请求体：紧凑 JSON 信封 {"v":2,"c":"<base64>"}。
//
// 签名算的就是这段字节（已用官方向量核对：紧凑格式、无空格）。
// 契约 §2.3 的示例写成 {"v": 2, "c": "..."}，带空格只是排版，线上必须是紧凑形式。
func RequestBody(sealed []byte) []byte {
	return []byte(`{"v":2,"c":"` + base64.StdEncoding.EncodeToString(sealed) + `"}`)
}

// Sign 用 sig 密钥对规范串做 HMAC-SHA256，返回 base64url（无填充）。
func Sign(sigKey []byte, canonical string) string {
	mac := hmac.New(sha256.New, sigKey)
	mac.Write([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// EncodeSealed 把密文字节编码为线上形式（标准 base64）。
func EncodeSealed(sealed []byte) string {
	return base64.StdEncoding.EncodeToString(sealed)
}

// DecodeSealed 解码线上的标准 base64 密文。
func DecodeSealed(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("aihub: sealed 不是合法 base64: %w", err)
	}
	return b, nil
}

// DecodeNonceHeader 解码 X-Dsh-Nonce 头（base64url 无填充）。
func DecodeNonceHeader(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

// EncodeNonceHeader 编码 nonce 为 base64url 无填充。
func EncodeNonceHeader(nonce []byte) string {
	return base64.RawURLEncoding.EncodeToString(nonce)
}

// RandomNonce 生成 12 字节随机 nonce。
func RandomNonce() ([]byte, error) {
	n := make([]byte, NonceSize)
	if _, err := rand.Read(n); err != nil {
		return nil, err
	}
	return n, nil
}

// VerifySignature 校验 X-Dsh-Sig（base64url 无填充的 HMAC-SHA256）。
// 常量时间比较，避免时序侧信道。
func VerifySignature(sigKey []byte, canonical, presented string) bool {
	want := Sign(sigKey, canonical)
	return subtle.ConstantTimeCompare([]byte(want), []byte(presented)) == 1
}

// SSEAAD 构造 SSE 逐帧封装的 AAD：v2|down|sse|<PATH>|<请求ts>|<请求nonce>|<帧序号>。
//
// 每帧一条独立密文（自己的 nonce），并且绑帧序号——这样"丢掉第 3 帧"不会让后面全部解不开，
// 同时"把 A 流的帧塞进 B 流"在 AEAD 这一层就不成立。
func SSEAAD(path string, ts int64, nonce string, seq int) []byte {
	return []byte(fmt.Sprintf("v2|down|sse|%s|%d|%s|%d", path, ts, nonce, seq))
}
