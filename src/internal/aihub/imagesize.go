package aihub

import (
	"io"
	"os"
)

// 图片文件头解析：只量宽高，不解码像素。
//
// 逐条对齐 DSH 0.5.237 lib/mobile/local-images.js 的 imageSizeOf / jpegOrientation /
// tiffOrientation：认 PNG、GIF、WebP（VP8X / VP8 / VP8L）、JPEG；JPEG 按 EXIF 朝向
// 5–8 对调宽高（竖拍照片像素是横的，播放器会转 90°）。
//
// 认不出来返回 ok=false：调用方按 DSH 的 `no-dims` 语义回 404，不拿假尺寸糊弄 ——
// App 拿到错尺寸会把历史消息的图片盒子画歪。

// headBytes 是量宽高只需要读的前若干字节。
//
// JPEG 的 SOF 段可能落在几百字节之后（前面有 EXIF/ICC），64KB 覆盖绝大多数实拍图；
// 与 DSH 的 HEAD_BYTES 同值。
const headBytes = 64 * 1024

func be16(b []byte) uint16 { return uint16(b[0])<<8 | uint16(b[1]) }
func be32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
func le16(b []byte) uint16 { return uint16(b[1])<<8 | uint16(b[0]) }
func le32(b []byte) uint32 {
	return uint32(b[3])<<24 | uint32(b[2])<<16 | uint32(b[1])<<8 | uint32(b[0])
}
func le24(b []byte) uint32 { return uint32(b[2])<<16 | uint32(b[1])<<8 | uint32(b[0]) }

// imageSizeOf 从文件头量出宽高。
func imageSizeOf(buf []byte) (width, height int, ok bool) {
	if len(buf) >= 24 && buf[0] == 0x89 && string(buf[1:4]) == "PNG" {
		return int(be32(buf[16:])), int(be32(buf[20:])), true
	}
	if len(buf) >= 10 && string(buf[0:3]) == "GIF" {
		return int(le16(buf[6:])), int(le16(buf[8:])), true
	}
	if len(buf) >= 30 && string(buf[0:4]) == "RIFF" && string(buf[8:12]) == "WEBP" {
		switch string(buf[12:16]) {
		case "VP8X":
			return 1 + int(le24(buf[24:])), 1 + int(le24(buf[27:])), true
		case "VP8 ":
			return int(le16(buf[26:]) & 0x3fff), int(le16(buf[28:]) & 0x3fff), true
		case "VP8L":
			if len(buf) < 25 {
				return 0, 0, false
			}
			bits := le32(buf[21:])
			return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, true
		}
		return 0, 0, false
	}
	if len(buf) >= 4 && buf[0] == 0xff && buf[1] == 0xd8 {
		orientation := jpegOrientation(buf)
		swap := orientation >= 5 && orientation <= 8
		at := 2
		for at+9 < len(buf) {
			if buf[at] != 0xff {
				at++
				continue
			}
			marker := buf[at+1]
			if marker == 0xd8 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
				at += 2
				continue
			}
			length := int(be16(buf[at+2:]))
			if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
				w := int(be16(buf[at+7:]))
				h := int(be16(buf[at+5:]))
				if swap {
					return h, w, true
				}
				return w, h, true
			}
			if length < 2 {
				return 0, 0, false
			}
			at += 2 + length
		}
		return 0, 0, false
	}
	return 0, 0, false
}

// jpegOrientation 读 APP1/EXIF 里的朝向值；读不到回 0（不当成错误）。
func jpegOrientation(buf []byte) int {
	at := 2
	for at+4 < len(buf) {
		if buf[at] != 0xff {
			at++
			continue
		}
		marker := buf[at+1]
		if marker == 0xd8 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			at += 2
			continue
		}
		// 到扫描数据了，后面不会再有 APP 段。
		if marker == 0xda {
			return 0
		}
		if at+2 > len(buf) {
			return 0
		}
		length := int(be16(buf[at+2:]))
		if length < 2 {
			return 0
		}
		if marker == 0xe1 && at+10 <= len(buf) && string(buf[at+4:at+10]) == "Exif\x00\x00" {
			return tiffOrientation(buf, at+10)
		}
		at += 2 + length
	}
	return 0
}

// tiffOrientation 读 EXIF 的 TIFF 头 → 朝向值；字节序按 `II` / `MM` 判。
func tiffOrientation(buf []byte, base int) int {
	if base+8 > len(buf) {
		return 0
	}
	order := string(buf[base : base+2])
	if order != "II" && order != "MM" {
		return 0
	}
	little := order == "II"
	u16 := func(at int) uint16 {
		if little {
			return le16(buf[at:])
		}
		return be16(buf[at:])
	}
	u32 := func(at int) uint32 {
		if little {
			return le32(buf[at:])
		}
		return be32(buf[at:])
	}
	if u16(base+2) != 42 {
		return 0
	}
	ifd := base + int(u32(base+4))
	if ifd < base || ifd+2 > len(buf) {
		return 0
	}
	count := int(u16(ifd))
	for i := 0; i < count; i++ {
		entry := ifd + 2 + i*12
		if entry+12 > len(buf) {
			return 0
		}
		if u16(entry) == 0x0112 {
			value := int(u16(entry + 8))
			if value >= 1 && value <= 8 {
				return value
			}
			return 0
		}
	}
	return 0
}

// headImageSize 读文件头量宽高；文件不在 / 空文件 / 不是位图都回 ok=false。
func headImageSize(path string) (width, height int, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() || st.Size() <= 0 {
		return 0, 0, false
	}
	n := st.Size()
	if n > headBytes {
		n = headBytes
	}
	buf := make([]byte, n)
	read, _ := io.ReadFull(f, buf)
	if read == 0 {
		return 0, 0, false
	}
	return imageSizeOf(buf[:read])
}
