package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"strings"

	"kite-agent/internal/perm"
)

// ImageResult 是一次工具调用产出的图片（随工具结果下发给界面，不进模型文本）。
//
// DataURL 用 data:image/<type>;base64,... 形式（App 的图片组件直接渲染 data URL）。
type ImageResult struct {
	MediaType string
	DataURL   string
	Name      string
	Width     int
	Height    int
	Bytes     int
}

// maxReadImageBytes 是 read_image 的单张图片硬上限（超过直接拒绝，避免读入超大文件）。
const maxReadImageBytes = 8 << 20 // 8 MB

// maxInlineImageBytes 是**内联给界面**的上限（base64 后约 2.7MB）。
// 超过它时仍返回文本摘要（路径/格式/尺寸/字节），但不塞 data URL —— App 对超大
// data URL 的图片解码会失败/卡死（用户反馈 read_image 缩略图看不了）。
const maxInlineImageBytes = 2 << 20 // 2 MB

// ReadImageTool 读取图片文件并把图片返回给界面（对齐 DSH 的 read_image）。
//
// 与 DSH 的差异（alpha 限制）：DSH 会把图片作为多模态内容回传给模型，本实现只把
// 图片挂到工具结果（界面可显示），模型收到的是文本摘要（路径/格式/尺寸/字节数）——
// 我们的 llm wire 目前只有文本消息，不做图片输入。
type ReadImageTool struct{}

func (t *ReadImageTool) Name() string { return "read_image" }
func (t *ReadImageTool) Description() string {
	return "读取一张 PNG/JPEG/GIF/WebP 图片并把图片返回给用户界面。参数 path（或 file_path）是图片路径；" +
		"返回文本摘要（格式/尺寸/字节数）。"
}

// Risk 只读：读取图片不修改任何东西。
func (t *ReadImageTool) Risk() perm.Risk { return perm.RiskRead }

func (t *ReadImageTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"图片路径（相对工作目录或工作目录内的绝对路径）"},
			"file_path":{"type":"string","description":"path 的别名（DSH 兼容）"},
			"description":{"type":"string","description":"用一句简短的英文祈使句概括这一步在做什么，会显示在手机上作为这一步的标题"}
		}
	}`)
}

func (t *ReadImageTool) Run(_ context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	p := strings.TrimSpace(a.Path)
	if p == "" {
		p = strings.TrimSpace(a.FilePath)
	}
	if p == "" {
		return "", fmt.Errorf("参数错误: 需要 path")
	}
	abs, err := resolve(env.WorkDir, p)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("读取图片失败: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s 是目录，不是图片", p)
	}
	if info.Size() > maxReadImageBytes {
		return "", fmt.Errorf("图片过大（%d 字节，上限 %d）", info.Size(), maxReadImageBytes)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", fmt.Errorf("读取图片失败: %w", err)
	}
	mediaType, width, height, err := sniffImage(data, filepath.Ext(abs))
	if err != nil {
		return "", err
	}
	dim := ""
	if width > 0 && height > 0 {
		dim = fmt.Sprintf("%dx%d，", width, height)
	}
	if len(data) > maxInlineImageBytes {
		// 超内联上限：只给文本摘要，绝不把巨大 base64 塞给界面。
		return fmt.Sprintf("图片过大（%s，%s%d 字节，超过内联上限 %d 字节），仅返回文本摘要，未附图片：%s",
			mediaType, dim, len(data), maxInlineImageBytes, abs), nil
	}
	img := ImageResult{
		MediaType: mediaType,
		DataURL:   "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data),
		Name:      filepath.Base(abs),
		Width:     width,
		Height:    height,
		Bytes:     len(data),
	}
	env.AddImage(img)
	return fmt.Sprintf("已读取图片：%s（%s，%s%d 字节）", abs, mediaType, dim, len(data)), nil
}

// sniffImage 按 magic bytes 识别格式（不信扩展名），并尽量读出尺寸。
func sniffImage(data []byte, ext string) (mediaType string, width, height int, err error) {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		mediaType = "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		mediaType = "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		mediaType = "image/gif"
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		mediaType = "image/webp"
	default:
		return "", 0, 0, fmt.Errorf("不是支持的图片格式（仅 PNG/JPEG/WebP/GIF）：%s", ext)
	}
	// stdlib 只解 png/jpeg/gif；webp 只认格式、不读尺寸（避免引额外依赖）。
	if mediaType != "image/webp" {
		cfg, _, derr := image.DecodeConfig(bytes.NewReader(data))
		if derr != nil {
			return "", 0, 0, fmt.Errorf("图片解码失败: %w", derr)
		}
		width, height = cfg.Width, cfg.Height
	}
	return mediaType, width, height, nil
}
