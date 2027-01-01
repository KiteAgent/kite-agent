package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestPNG(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestReadImageTool：读 PNG → 图片挂到 Env.Images（data URL + 尺寸/字节），
// 文本摘要是路径/格式/尺寸；拒绝目录外路径与非图片。
func TestReadImageTool(t *testing.T) {
	dir := t.TempDir()
	writeTestPNG(t, dir, "pic.png", 4, 3)
	env := &Env{WorkDir: dir, SessionID: "s1"}
	toolObj := &ReadImageTool{}
	out, err := toolObj.Run(context.Background(), json.RawMessage(`{"path":"pic.png"}`), env)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out, "4x3") || !strings.Contains(out, "image/png") {
		t.Errorf("摘要 = %q", out)
	}
	if len(env.Images) != 1 {
		t.Fatalf("Images = %d, want 1", len(env.Images))
	}
	im := env.Images[0]
	if im.MediaType != "image/png" || im.Width != 4 || im.Height != 3 || im.Bytes <= 0 {
		t.Errorf("image result = %+v", im)
	}
	if !strings.HasPrefix(im.DataURL, "data:image/png;base64,") {
		t.Errorf("DataURL 前缀不对: %.40s", im.DataURL)
	}
	if im.Name != "pic.png" {
		t.Errorf("Name = %q", im.Name)
	}
	// file_path 别名（DSH 兼容）
	env2 := &Env{WorkDir: dir}
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"file_path":"pic.png"}`), env2); err != nil {
		t.Fatalf("file_path: %v", err)
	}
	if len(env2.Images) != 1 {
		t.Errorf("file_path 别名未产出图片")
	}
	// 非图片 / 越界路径
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"path":"a.txt"}`), &Env{WorkDir: dir}); err == nil {
		t.Error("非图片应报错")
	}
	outside := filepath.Join(t.TempDir(), "x.png")
	writeTestPNG(t, filepath.Dir(outside), filepath.Base(outside), 2, 2)
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"path":"`+outside+`"}`), &Env{WorkDir: dir}); err == nil {
		t.Error("工作目录外路径应拒绝")
	}
}

// TestReadImageRegistered：内置注册表里有 read_image（模型可见）。
func TestReadImageRegistered(t *testing.T) {
	r := NewRegistry()
	r.RegisterBuiltins()
	if _, ok := r.Get("read_image"); !ok {
		t.Fatal("RegisterBuiltins 未注册 read_image")
	}
}

// TestReadImageTooLargeFallsBackToText：超过内联上限（2MB）的图片不挂 data URL，
// 只返回文本摘要（避免 App 解码巨大 data URL 卡死/缩略图不显示）。
func TestReadImageTooLargeFallsBackToText(t *testing.T) {
	dir := t.TempDir()
	// 合法 1x1 PNG + 3MB 尾部（PNG 解码器读 IHDR 即可；头部 magic/尺寸有效）
	base := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	// 用标准 1x1 PNG 内容
	small := writeTestPNG(t, dir, "small.png", 1, 1)
	raw, err := os.ReadFile(small)
	if err != nil {
		t.Fatal(err)
	}
	big := append(append([]byte{}, raw...), make([]byte, 3<<20)...)
	_ = base
	path := filepath.Join(dir, "big.png")
	if err := os.WriteFile(path, big, 0o600); err != nil {
		t.Fatal(err)
	}
	env := &Env{WorkDir: dir}
	out, err := (&ReadImageTool{}).Run(context.Background(), json.RawMessage(`{"path":"big.png"}`), env)
	if err != nil {
		t.Fatalf("大图应降级为文本摘要而不是报错: %v", err)
	}
	if len(env.Images) != 0 {
		t.Errorf("超内联上限不应挂图片: %d", len(env.Images))
	}
	if !strings.Contains(out, "过大") || !strings.Contains(out, "仅返回文本摘要") {
		t.Errorf("摘要 = %q", out)
	}
}
