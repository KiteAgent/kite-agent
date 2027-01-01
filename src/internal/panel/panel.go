// Package panel 托管 AI-HUB 的网页控制台。
//
// ## 为什么换回 DSH 那份 4 MB 页面
//
// 早前版本（2026-12-31 上半天）自研过一份 14 KB 的 vanilla 页面，理由是 DSH 那份在
// iPhone iOS 15.8 Safari 上「脚本既不执行也不报错、#root 一直为空」。
//
// 后来定位到**真正的根因**：那份页面的 bundle 本身没有问题（没有任何 import/export，
// 可以被 `new Function` 当作经典脚本解析），问题是它被包在 `<script type="module">`
// 里——**内联 module 脚本在 iOS 15.8 Safari 上不执行**，而 module 的错误又不进
// `window.onerror`，所以表现为「静默失败」。
//
// 修复方式：把内联 module 脚本从 <head> 挪到 </body> 之前、去掉 `type="module"`，
// 变成经典脚本。这样既保住 DSH 原版功能，又绕开了那个兼容性坑。
//
// 自研的 lite 页保留在 `/api/relay/panel/console-lite`，作为极简回退。
package panel

import (
	_ "embed"
	"net/http"
)

//go:embed assets/console.html
var consoleHTML []byte

//go:embed assets/console-lite.html
var liteHTML []byte

// Size 返回主页面字节数。
func Size() int { return len(consoleHTML) }

// LiteSize 返回回退页面字节数。
func LiteSize() int { return len(liteHTML) }

// IsConsolePath 判断是否是控制台路径。
func IsConsolePath(p string) bool {
	switch p {
	case "/api/relay/panel/console", "/api/relay/panel", "/panel", "/":
		return true
	}
	return false
}

// IsLitePath 判断是否是回退页面路径。
func IsLitePath(p string) bool {
	return p == "/api/relay/panel/console-lite"
}

// Handler 返回控制台处理器。
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(consoleHTML)
	})
}

// LiteHandler 返回回退页面处理器。
func LiteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(liteHTML)
	})
}
