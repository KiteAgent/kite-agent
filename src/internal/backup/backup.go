// Package backup 实现会话文件的删除前自动备份与定时快照。
//
// 2026-12-31 事故后引入：任何「删除会话文件」的动作都必须先成功落一份 tar.gz
// （含 manifest.json：deletedAt/ids/reason/count），备份失败则拒绝删除。
package backup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrBackupFailed 是备份失败的错误标记（端点据此回 backup-failed 并拒绝删除）。
var ErrBackupFailed = errors.New("backup-failed")

// Manifest 是备份包里的 manifest.json。
type Manifest struct {
	DeletedAt string   `json:"deletedAt"`
	IDs       []string `json:"ids"`
	Reason    string   `json:"reason"`
	Count     int      `json:"count"`
}

// Sessions 把 ids 对应的会话文件（<sessionDir>/<id>.jsonl）打包到
// dir/sessions-<YYYYmmdd-HHMMSS>.tar.gz，并写入 manifest.json。
//
// 只要有一份要删的文件存在，就必须进包；写包/压缩/落盘任何一步失败都返回
// ErrBackupFailed（调用方必须拒绝删除）。不存在的文件不阻断备份（它已在盘上消失），
// 但仍列在 manifest.ids 里。
func Sessions(sessionDir, dir string, ids []string, reason string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("%w: 未配置备份目录", ErrBackupFailed)
	}
	if len(ids) == 0 {
		return "", fmt.Errorf("%w: 没有要备份的会话", ErrBackupFailed)
	}
	if sessionDir == "" {
		return "", fmt.Errorf("%w: 未配置会话目录", ErrBackupFailed)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("%w: 创建备份目录失败: %v", ErrBackupFailed, err)
	}
	now := time.Now()
	path := backupPath(dir, now)
	if err := writeArchive(path, Manifest{
		DeletedAt: now.Format(time.RFC3339),
		IDs:       append([]string(nil), ids...),
		Reason:    reason,
		Count:     len(ids),
	}, sessionDir, ids, now); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("%w: %v", ErrBackupFailed, err)
	}
	return path, nil
}

// backupPath 生成不冲突的文件名：sessions-<ts>.tar.gz，同秒冲突时追加 -2/-3…
func backupPath(dir string, now time.Time) string {
	base := "sessions-" + now.Format("20060102-150405")
	path := filepath.Join(dir, base+".tar.gz")
	for i := 2; ; i++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path
		}
		path = filepath.Join(dir, fmt.Sprintf("%s-%d.tar.gz", base, i))
	}
}

func writeArchive(path string, manifest Manifest, sessionDir string, ids []string, now time.Time) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	writeErr := func() error {
		body, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return err
		}
		if err := writeTarFile(tw, "manifest.json", body, now); err != nil {
			return err
		}
		for _, id := range ids {
			data, err := os.ReadFile(filepath.Join(sessionDir, id+".jsonl"))
			if err != nil {
				if os.IsNotExist(err) {
					continue // 文件已经不在了；manifest 里仍记着 id
				}
				return err
			}
			if err := writeTarFile(tw, id+".jsonl", data, now); err != nil {
				return err
			}
		}
		return nil
	}()
	closeErr := tw.Close()
	gzErr := gz.Close()
	fErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if gzErr != nil {
		return gzErr
	}
	if fErr != nil {
		return fErr
	}
	return os.Rename(tmp, path)
}

func writeTarFile(tw *tar.Writer, name string, data []byte, mod time.Time) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    int64(len(data)),
		ModTime: mod,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// SessionIDs 列出 sessionDir 下全部会话 id（*.jsonl，升序）。
func SessionIDs(sessionDir string) ([]string, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		out = append(out, strings.TrimSuffix(e.Name(), ".jsonl"))
	}
	sort.Strings(out)
	return out, nil
}

// Prune 删除 dir 下超过 maxAge 的 sessions-*.tar.gz，返回删除个数。
// 只处理该目录本层（hourly 子目录由调用方单独 Prune 或由脚本清理）。
func Prune(dir string, maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "sessions-") || !strings.HasSuffix(name, ".tar.gz") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, name)); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}
