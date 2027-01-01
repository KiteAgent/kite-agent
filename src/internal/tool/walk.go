package tool

// 目录遍历的公共约束：跳过生成物目录、尊重 context、限制扫描预算。
//
// 2027-01 实测：一次 `grep path="."` 从工作区根递归，扫到 16835 个文件
// （绝大多数在 tmp/ 的 Go 构建缓存里），只读 17MB 数据却耗时 75 秒；
// 整轮 2 分 4 秒、进程 rchar 2.4GB。瓶颈是**文件数**不是数据量，所以三件事一起做：
//
//  1. 遍历时跳过 tmp/ data/ bin/ 这类生成物与缓存目录（显式指定则照常搜）；
//  2. 按文件数 / 字节数 / 耗时设预算，触顶停止并**明说结果可能不完整**；
//  3. 每步检查 ctx，取消或超时立刻返回明确错误，不拿半截结果冒充完整结果。

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// walkSkipDirs 是遍历时跳过的目录名（生成物 / 依赖 / 缓存 / VCS）。
//
// 只在**递归进入**时生效：用户显式把 path 指向它们（p == root）时照常搜索 ——
// 否则 `grep path="tmp"` 会永远搜不到东西。
var walkSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".venv":        true,
	"__pycache__":  true,
	".pnpm":        true,
	"tmp":          true,
	"data":         true,
	"bin":          true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".cache":       true,
}

// skipDir 判断遍历中这个目录要不要整棵跳过。
//
// root 是本次遍历的起点：起点本身永不跳过（显式指定的范围必须能搜）。
func skipDir(root, p, name string) bool {
	if p == root {
		return false
	}
	return walkSkipDirs[name]
}

// walkLimits 是遍历预算；0 表示该项不限。
type walkLimits struct {
	// MaxFiles 是最多读多少个文件。
	MaxFiles int
	// MaxBytes 是最多读多少字节。
	MaxBytes int64
	// MaxDur 是最多扫多久。
	MaxDur time.Duration
}

// defaultWalkLimits 是内置上限，防再次卡死。
var defaultWalkLimits = walkLimits{
	MaxFiles: 20000,
	MaxBytes: 64 << 20,
	MaxDur:   10 * time.Second,
}

// walkState 累计预算消耗，并记住「为什么停」。
type walkState struct {
	limits walkLimits
	start  time.Time
	files  int
	bytes  int64
	// stopReason 非空＝预算触顶，结果可能不完整。
	stopReason string
	// walkErr 是遍历中遇到的第一个真实错误（权限、IO 等）。
	walkErr error
}

func newWalkState(l walkLimits) *walkState { return &walkState{limits: l, start: time.Now()} }

// ctxErr 把 context 的取消/超时翻译成明确错误；没取消回 nil。
func (s *walkState) ctxErr(ctx context.Context, tool string) error {
	if ctx == nil {
		return nil
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s 已超时（耗时 %s）：请缩小 path 或加 glob 过滤", tool, humanDuration(time.Since(s.start)))
	}
	return fmt.Errorf("%s 已取消，结果不完整: %w", tool, err)
}

// expired 报告耗时预算是否已经触顶（触顶会记下原因）。
func (s *walkState) expired() bool {
	if s.stopReason != "" {
		return true
	}
	if s.limits.MaxDur <= 0 {
		return false
	}
	if elapsed := time.Since(s.start); elapsed > s.limits.MaxDur {
		s.stopReason = fmt.Sprintf("已扫描 %s（上限 %s）", humanDuration(elapsed), humanDuration(s.limits.MaxDur))
		return true
	}
	return false
}

// take 记一个即将读取的文件及其字节数；返回 false 表示预算触顶、调用方应停止遍历。
func (s *walkState) take(size int64) bool {
	if s.stopReason != "" {
		return false
	}
	if s.limits.MaxFiles > 0 && s.files+1 > s.limits.MaxFiles {
		s.stopReason = fmt.Sprintf("已扫描 %d 个文件（上限 %d）", s.limits.MaxFiles, s.limits.MaxFiles)
		return false
	}
	s.files++
	if size > 0 && s.limits.MaxBytes > 0 {
		if s.bytes+size > s.limits.MaxBytes {
			s.stopReason = fmt.Sprintf("已读取 %s（上限 %s）", humanBytes(s.bytes+size), humanBytes(s.limits.MaxBytes))
			return false
		}
		s.bytes += size
	}
	return true
}

// note 是追加在结果后面的说明：触顶与读取失败都必须说出来。
func (s *walkState) note() string {
	var out string
	if s.stopReason != "" {
		out = "结果可能不完整：" + s.stopReason + "。请缩小 path 或加 glob 过滤"
	}
	if s.walkErr != nil {
		if out != "" {
			out += "；"
		}
		out += "部分路径无法读取：" + s.walkErr.Error()
	}
	return out
}

// rememberErr 只记第一个真实错误：后面的同类错误不再重复刷屏。
func (s *walkState) rememberErr(p string, err error) {
	if s.walkErr == nil && err != nil {
		s.walkErr = fmt.Errorf("%s: %w", p, err)
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func humanDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(100 * time.Millisecond).String()
}
