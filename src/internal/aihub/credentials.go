package aihub

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 默认有效期一年（对齐 DSH 的 DEFAULT_TTL_MS = 365 * 24 * 3600 * 1000）。
const DefaultCredentialTTL = 365 * 24 * time.Hour

// Credential 是一条设备凭据记录。
//
// **盘上只存整串的 sha256**，不存明文（对齐 DSH）：库里泄露也换不出凭据。
// 唯一例外是 DeviceKey / KeyID —— 协议 v2 的逐请求签名要拿 deviceKey 重算，
// 只能明文保存。
type Credential struct {
	// InstanceID 是签发它的宿主实例号
	InstanceID string `json:"instanceId"`
	// DeviceID 是设备标识
	DeviceID string `json:"deviceId"`
	// Hash 是凭据整串的 sha256（十六进制）
	Hash string `json:"hash"`
	// CreatedAt / LastInteractionAt / ExpiresAt 均为毫秒时间戳
	CreatedAt         int64 `json:"createdAt"`
	LastInteractionAt int64 `json:"lastInteractionAt"`
	// ExpiresAt 为 0 表示不过期
	ExpiresAt int64 `json:"expiresAt,omitempty"`
	// RevokedAt 非 0 表示已吊销
	RevokedAt int64 `json:"revokedAt,omitempty"`
	// Format 是凭据格式标识（t1）
	Format string `json:"format"`
	// DeviceKey 是设备主密钥（base64url 43 字符）——验签需要
	DeviceKey string `json:"deviceKey,omitempty"`
	// KeyID 是设备密钥标识（16 位小写十六进制）
	KeyID string `json:"keyId,omitempty"`
	// 设备元信息（手机不上报就为空）
	Name       string `json:"name,omitempty"`
	Platform   string `json:"platform,omitempty"`
	OSVersion  string `json:"osVersion,omitempty"`
	AppVersion string `json:"appVersion,omitempty"`
	Model      string `json:"model,omitempty"`
}

// Live 判断记录是否可用（未吊销、未过期）。
func (c *Credential) Live(now time.Time) bool {
	if c == nil || c.RevokedAt != 0 {
		return false
	}
	if c.ExpiresAt != 0 && c.ExpiresAt <= now.UnixMilli() {
		return false
	}
	return true
}

// CredentialStore 是设备凭据库。
//
// 并发安全：所有方法都加锁；落盘用临时文件 + rename，避免写一半被读到。
type CredentialStore struct {
	mu          sync.Mutex
	path        string
	records     []*Credential
	byHash      map[string]*Credential
	loadedMtime time.Time
}

// credentialFile 是盘上的结构（含 version 便于将来迁移）。
type credentialFile struct {
	Version int           `json:"version"`
	Records []*Credential `json:"records"`
}

// OpenCredentialStore 打开（或创建）凭据库文件。
func OpenCredentialStore(path string) (*CredentialStore, error) {
	s := &CredentialStore{path: path, byHash: map[string]*Credential{}}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("aihub: 创建凭据目录失败: %w", err)
	}
	if raw, err := os.ReadFile(path); err == nil {
		var f credentialFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("aihub: 解析凭据库失败: %w", err)
		}
		s.records = f.Records
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("aihub: 读取凭据库失败: %w", err)
	}
	s.reindex()
	return s, nil
}

// reindex 重建哈希索引。调用方必须持锁。
func (s *CredentialStore) reindex() {
	s.byHash = make(map[string]*Credential, len(s.records))
	for _, r := range s.records {
		if r != nil && r.Hash != "" {
			s.byHash[r.Hash] = r
		}
	}
}

// Save 落盘。临时文件 + rename 保证原子性。
func (s *CredentialStore) Save() error {
	body, err := json.MarshalIndent(credentialFile{Version: 1, Records: s.records}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Issue 签发一枚新凭据，返回**明文凭据串**与记录。
//
// 凭据格式对齐 DSH 的 T1：`<instanceId>.<exp秒>.<32字节base64url>`。
// 同一个串同时充当 Bearer、cookie 与 X-Dsh-Device-Credential。
func (s *CredentialStore) Issue(instanceID string, device map[string]string, ttl time.Duration, deviceKey, keyID string) (string, *Credential, error) {
	if instanceID == "" {
		return "", nil, fmt.Errorf("aihub: 签发需要 instanceId")
	}
	if ttl <= 0 {
		ttl = DefaultCredentialTTL
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", nil, err
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	credential := fmt.Sprintf("%s.%d.%s",
		instanceID, expiresAt.Unix(), base64.RawURLEncoding.EncodeToString(random))

	deviceID := device["deviceId"]
	if deviceID == "" {
		deviceID = device["id"]
	}
	if deviceID == "" {
		id := make([]byte, 16)
		rand.Read(id)
		deviceID = hex.EncodeToString(id)
	}

	hash := Digest(credential)

	s.mu.Lock()
	s.pruneLocked(now)

	// ★ 按 deviceId **upsert**，不是无条件 append。
	//
	// 实测踩过：每次配对都 append 一条新记录，同一台 iPhone 在设备列表里
	// 出现 4 次（`fbb71aea…` × 4），解绑也只解掉其中一条，剩下几条还在活跃列表里。
	// DSH 的凭据库是「一台设备一条记录」，重新配对是换发凭据而不是新增设备。
	rec := s.recordByDeviceLocked(deviceID)
	if rec != nil {
		// 已存在：换发凭据并清除吊销状态（重新扫码 = 重新启用这台设备）
		if rec.Hash != hash {
			delete(s.byHash, rec.Hash)
		}
		rec.Hash = hash
		rec.ExpiresAt = expiresAt.UnixMilli()
		rec.Format = "t1"
		rec.RevokedAt = 0
		rec.InstanceID = instanceID
		if deviceKey != "" {
			rec.DeviceKey = deviceKey
		}
		if keyID != "" {
			rec.KeyID = keyID
		}
		// 设备自述的信息只在非空时覆盖，避免老客户端少报几个字段就把已有的清空
		rec.Name = firstNonEmpty(device["name"], rec.Name)
		rec.Platform = firstNonEmpty(device["platform"], rec.Platform)
		rec.OSVersion = firstNonEmpty(device["osVersion"], rec.OSVersion)
		rec.AppVersion = firstNonEmpty(device["appVersion"], rec.AppVersion)
		rec.Model = firstNonEmpty(device["model"], rec.Model)
	} else {
		rec = &Credential{
			InstanceID:        instanceID,
			DeviceID:          deviceID,
			Hash:              hash,
			CreatedAt:         now.UnixMilli(),
			LastInteractionAt: 0,
			ExpiresAt:         expiresAt.UnixMilli(),
			Format:            "t1",
			DeviceKey:         deviceKey,
			KeyID:             keyID,
			Name:              device["name"],
			Platform:          device["platform"],
			OSVersion:         device["osVersion"],
			AppVersion:        device["appVersion"],
			Model:             device["model"],
		}
		s.records = append(s.records, rec)
	}
	s.byHash[rec.Hash] = rec
	err := s.Save()
	s.mu.Unlock()
	if err != nil {
		return "", nil, err
	}
	return credential, rec, nil
}

// recordByDeviceLocked 按 deviceId 找记录（调用方必须已持锁）。
//
// 返回的是**最新的一条**：历史脏数据里同一 deviceId 可能有多条（早期 append 的坑），
// 这里取 CreatedAt 最大的那个来更新。
func (s *CredentialStore) recordByDeviceLocked(deviceID string) *Credential {
	var found *Credential
	for _, r := range s.records {
		if r.DeviceID != deviceID {
			continue
		}
		if found == nil || r.CreatedAt > found.CreatedAt {
			found = r
		}
	}
	return found
}

// firstNonEmpty 返回第一个非空串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Digest 返回凭据的 sha256 十六进制摘要。
func Digest(credential string) string {
	sum := sha256.Sum256([]byte(credential))
	return hex.EncodeToString(sum[:])
}

// Lookup 按凭据整串查记录。instanceID 非空时要求匹配。
//
// 每次调用都重读盘（统计 mtime），这样外部进程签发的新设备能被立刻看到——
// 这是 DSH 踩过的坑：只在启动时 load 一次，后配对的设备会永远查不到。
func (s *CredentialStore) Lookup(credential, instanceID string) *Credential {
	if credential == "" {
		return nil
	}
	hash := Digest(credential)
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChanged()
	rec, ok := s.byHash[hash]
	if !ok {
		return nil
	}
	if instanceID != "" && rec.InstanceID != instanceID {
		return nil
	}
	return rec
}

// ByKeyID 按 keyId 找记录（v2 验签入口）。
func (s *CredentialStore) ByKeyID(keyID string) *Credential {
	if keyID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChanged()
	for _, r := range s.records {
		if r.KeyID == keyID && r.DeviceKey != "" {
			return r
		}
	}
	return nil
}

// mtime 是上次读盘的文件修改时间。存在 s 上避免每次多一次字段。
var _ = time.Now

// reloadIfChanged 在文件变化时重读（调用方持锁）。
func (s *CredentialStore) reloadIfChanged() error {
	info, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	if s.loadedMtime == info.ModTime() {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var f credentialFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	s.records = f.Records
	s.reindex()
	s.loadedMtime = info.ModTime()
	return nil
}

// Renew 顺手续期（滑动过期）。
//
// DSH 的策略：剩余有效期不到一半时才续，避免每次请求都写盘。
func (s *CredentialStore) Renew(rec *Credential) error {
	if rec == nil || rec.ExpiresAt == 0 {
		return nil
	}
	now := time.Now()
	half := rec.CreatedAt + (rec.ExpiresAt-rec.CreatedAt)/2
	if now.UnixMilli() < half {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec.ExpiresAt = now.Add(DefaultCredentialTTL).UnixMilli()
	rec.LastInteractionAt = now.UnixMilli()
	return s.Save()
}

// Touch 记录最近交互时间（不写盘，只在内存；下一次 Save 才落盘）。
func (s *CredentialStore) Touch(rec *Credential) {
	if rec == nil {
		return
	}
	s.mu.Lock()
	rec.LastInteractionAt = time.Now().UnixMilli()
	s.mu.Unlock()
}

// RevokeByDevice 吊销一台设备名下的所有记录，返回吊销条数。
func (s *CredentialStore) RevokeByDevice(deviceID string) (int, error) {
	now := time.Now().UnixMilli()
	n := 0
	s.mu.Lock()
	for _, r := range s.records {
		if r.DeviceID == deviceID && r.RevokedAt == 0 {
			r.RevokedAt = now
			n++
		}
	}
	var err error
	if n > 0 {
		err = s.Save()
	}
	s.mu.Unlock()
	return n, err
}

// RevokeAll 吊销全部设备，返回条数。
func (s *CredentialStore) RevokeAll() (int, error) {
	now := time.Now().UnixMilli()
	s.mu.Lock()
	n := 0
	for _, r := range s.records {
		if r.RevokedAt == 0 {
			r.RevokedAt = now
			n++
		}
	}
	var err error
	if n > 0 {
		err = s.Save()
	}
	s.mu.Unlock()
	return n, err
}

// List 返回全部记录（含已吊销，供面板展示）。
func (s *CredentialStore) List() []*Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChanged()
	return dedupeByDevice(s.records)
}

// dedupeByDevice 按 deviceId 去重，每台设备只留最新的一条。
//
// 为什么需要：早期 `Issue()` 是无条件 append，同一台 iPhone 存了 4 条记录；
// 解绑只作用在其中一条，剩下几条还留在活跃列表里（用户看到的就是「解绑了还在」）。
// 不能只在写入侧修（老数据已经脏了），读取侧也要能自愈。
//
// 选「最新」的依据是 CreatedAt，它代表最近一次配对/换发。
func dedupeByDevice(records []*Credential) []*Credential {
	if len(records) < 2 {
		out := make([]*Credential, len(records))
		copy(out, records)
		return out
	}
	order := make([]string, 0, len(records))
	best := make(map[string]*Credential, len(records))
	for _, r := range records {
		if r == nil || r.DeviceID == "" {
			continue
		}
		prev, ok := best[r.DeviceID]
		if !ok {
			order = append(order, r.DeviceID)
			best[r.DeviceID] = r
			continue
		}
		if r.CreatedAt > prev.CreatedAt {
			best[r.DeviceID] = r
		}
	}
	out := make([]*Credential, 0, len(order))
	for _, id := range order {
		out = append(out, best[id])
	}
	return out
}

// Compact 把重复记录**落盘**清掉（去重后写回）。
//
// 读取侧的去重只是「显示正确」，磁盘上仍是脏数据；Compaction 让它们在下次
// 启动时就干净。返回被合并掉的条数。
func (s *CredentialStore) Compact() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadIfChanged()
	before := len(s.records)
	// 按 deviceId 分组，只留每组里 CreatedAt 最大的那条
	order := make([]string, 0, before)
	best := make(map[string]*Credential, before)
	for _, r := range s.records {
		if r == nil || r.DeviceID == "" {
			continue
		}
		prev, ok := best[r.DeviceID]
		if !ok {
			order = append(order, r.DeviceID)
			best[r.DeviceID] = r
			continue
		}
		if r.CreatedAt > prev.CreatedAt {
			best[r.DeviceID] = r
		}
	}
	if len(best) == before {
		return 0
	}
	kept := make([]*Credential, 0, len(order))
	s.byHash = make(map[string]*Credential, len(order))
	for _, id := range order {
		r := best[id]
		kept = append(kept, r)
		s.byHash[r.Hash] = r
	}
	// 同组里被合并掉的旧记录，它们的 hash 必须失效：
	// 否则用旧凭据仍能通过鉴权（那台设备已经被换发过凭据了）。
	s.records = kept
	_ = s.Save()
	return before - len(kept)
}

// pruneLocked 清理过期很久的记录（对齐 DSH 的 PRUNE_GRACE）。
func (s *CredentialStore) pruneLocked(now time.Time) {
	const grace = 30 * 24 * time.Hour
	keep := s.records[:0]
	for _, r := range s.records {
		if r.ExpiresAt != 0 && r.ExpiresAt+grace.Milliseconds() < now.UnixMilli() {
			continue
		}
		keep = append(keep, r)
	}
	s.records = keep
}

// hashEquals 常量时间比较（用于校验，不用于索引）。
func hashEquals(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
