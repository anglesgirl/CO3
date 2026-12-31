// browser.go —— 浏览器 TLS/HTTP 指纹统一画像（我方模块，与上游无关，
// 同步上游时整体保留本文件即可）。
//
// 目标画像：Chrome 131（Android 手机端）。两条链路必须一致：
//   - TLS ClientHello：uTLS HelloChrome_131 —— cipher 顺序、扩展顺序、
//     supported_groups、key shares、ALPN(h2,http/1.1)、GREASE、ECH 扩展
//     全部按真 Chrome 131 排列，JA3/JA4 与桌面/移动 Chrome 131 对齐。
//   - HTTP 头：User-Agent / Sec-CH-UA* 版本与 ClientHello 同为 131；
//     Accept-Language、Sec-Fetch-* 按浏览器惯例补齐（已有则保留，
//     避免覆盖 WebView 子资源请求的真实取值）。
//
// WebView（系统 UA）与 RN（无 UA/OkHttp UA）进入 Go 代理后都归一到这一
// 画像，避免"TLS 是 Chrome、UA 是 Go-http-client"这类自相矛盾的指纹。
// 注意残留差异（已知、接受）：Go net/http 的 HTTP/2 SETTINGS 帧与
// HPACK 头顺序仍是 Go 栈特征，无法靠改头值消除；不在此做绕挑战逻辑。
package echproxy

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"

	utls "github.com/refraction-networking/utls"
)

// chromeProfile 是全应用统一的浏览器画像版本，UA 与 Sec-CH-UA 必须同步改。
const chromeMajor = "131"

// browserUserAgent 返回与 ClientHello（HelloChrome_131）版本一致的 UA。
func browserUserAgent() string {
	return "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/" + chromeMajor + ".0.0.0 Mobile Safari/537.36"
}

func browserSecChUa() string {
	return `"Chromium";v="` + chromeMajor + `", "Google Chrome";v="` + chromeMajor + `", "Not_A Brand";v="24"`
}

// newChromeTLSConfig 构造 uTLS 配置：ECH 时 MinVersion 必须 TLS13
// （uTLS 校验），普通 TLS 允许 TLS12（与 Chrome 的最低版本策略接近）。
func newChromeTLSConfig(serverName string, echList []byte, insecure bool, rootCAs *x509.CertPool) *utls.Config {
	var minVer uint16 = utls.VersionTLS12
	if len(echList) > 0 {
		minVer = utls.VersionTLS13
	}
	return &utls.Config{
		ServerName:                     serverName,
		MinVersion:                     minVer,
		NextProtos:                     []string{"h2", "http/1.1"},
		InsecureSkipVerify:             insecure,
		RootCAs:                        rootCAs,
		EncryptedClientHelloConfigList: echList,
	}
}

// browserTLSClient 用 Chrome ClientHello 包一层连接。
// 返回 *utls.UConn（实现 net.Conn），ConnectionState().ECHAccepted 可用。
func browserTLSClient(raw net.Conn, cfg *utls.Config) *utls.UConn {
	return utls.UClient(raw, cfg, utls.HelloChrome_131)
}

// negotiatedConn 包装 *utls.UConn，并额外提供标准库 crypto/tls 的连接状态。
// 背景（2026-12-31 真机 malformed HTTP response 定位）：net/http 判断连接
// 是否已协商 h2 时，Go 1.26 只认 *tls.Conn 类型断言、Go 1.27+ 认
// ConnectionState() tls.ConnectionState 接口；utls 的 ConnectionState 是
// 独立类型（非 alias），两种识别都落空，协商到 h2 的连接被当 HTTP/1.1
// 解析。本包装把 uTLS 状态逐字段复制为标准状态（proto 保留原始 ALPN
// 结果供 hostTransport 分发），使标准库与 x/net/http2 都能识别协商结果。
// 注：标准状态的 ekm 闭包两边均不导出、无法复制，ExportKeyingMaterial
// 不可用；net/http 客户端路径不调用它。
type negotiatedConn struct {
	*utls.UConn
	proto string
	state tls.ConnectionState
}

// ConnectionState 返回标准库视角的连接状态（NegotiatedProtocol 等）。
func (c *negotiatedConn) ConnectionState() tls.ConnectionState { return c.state }

// wrapNegotiated 在握手成功后把 *utls.UConn 包装为 negotiatedConn。
// 必须在 HandshakeContext 成功后调用（状态字段此时才完整）。
func wrapNegotiated(tc *utls.UConn) *negotiatedConn {
	us := tc.ConnectionState()
	return &negotiatedConn{
		UConn: tc,
		proto: us.NegotiatedProtocol,
		state: tls.ConnectionState{
			Version:                     us.Version,
			HandshakeComplete:           us.HandshakeComplete,
			DidResume:                   us.DidResume,
			CipherSuite:                 us.CipherSuite,
			NegotiatedProtocol:          us.NegotiatedProtocol,
			NegotiatedProtocolIsMutual:  us.NegotiatedProtocolIsMutual,
			ServerName:                  us.ServerName,
			PeerCertificates:            us.PeerCertificates,
			VerifiedChains:              us.VerifiedChains,
			SignedCertificateTimestamps: us.SignedCertificateTimestamps,
			OCSPResponse:                us.OCSPResponse,
			TLSUnique:                   us.TLSUnique,
			ECHAccepted:                 us.ECHAccepted,
		},
	}
}

// normalizeBrowserHeaders 把出站请求头归一到 Chrome 画像。
// 调用时机：ServeHTTP 已完成 Referer/Origin 的 127→官方域名改写之后。
// 保留业务头（Cookie/Content-Type/Authorization 等）与调用方已有
// Sec-Fetch-*（WebView 子资源请求自带正确取值），仅补缺失项。
func normalizeBrowserHeaders(req *http.Request) {
	h := req.Header
	// Accept-Encoding 交给 Go Transport 自动协商（gzip），手动声明
	// "gzip, deflate" 这类非浏览器取值组合反而是特征。
	h.Del("Accept-Encoding")
	// Go/RN 残留特征头清理。
	h.Del("X-Forwarded-For")
	h.Del("X-Forwarded-Host")
	h.Del("X-Forwarded-Proto")

	// UA 强制与 ClientHello 同版本（WebView 系统 UA 版本与 131 不一致
	// 时以统一画像为准，避免两条链路互相矛盾）。
	h.Set("User-Agent", browserUserAgent())
	h.Set("Sec-CH-UA", browserSecChUa())
	if h.Get("Sec-CH-UA-Mobile") == "" {
		h.Set("Sec-CH-UA-Mobile", "?1")
	}
	if h.Get("Sec-CH-UA-Platform") == "" {
		h.Set("Sec-CH-UA-Platform", `"Android"`)
	}

	if h.Get("Accept") == "" {
		h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	}
	if h.Get("Accept-Language") == "" {
		h.Set("Accept-Language", "en-US,en;q=0.9")
	}

	// Sec-Fetch-*：仅缺失时按"文档导航"补齐（RN fetch 的页面请求
	// 本质是文档获取；WebView 子请求自带这些头，不会走到这里）。
	if h.Get("Sec-Fetch-Mode") == "" {
		h.Set("Sec-Fetch-Mode", "navigate")
	}
	if h.Get("Sec-Fetch-Site") == "" {
		// 同站导航（Referer 已是官方域名）或直接输入地址（无 Referer）。
		if h.Get("Referer") != "" {
			h.Set("Sec-Fetch-Site", "same-origin")
		} else {
			h.Set("Sec-Fetch-Site", "none")
		}
	}
	if h.Get("Sec-Fetch-Dest") == "" {
		h.Set("Sec-Fetch-Dest", "document")
	}
	if h.Get("Sec-Fetch-User") == "" && h.Get("Sec-Fetch-Mode") == "navigate" {
		h.Set("Sec-Fetch-User", "?1")
	}
	if h.Get("Upgrade-Insecure-Requests") == "" {
		h.Set("Upgrade-Insecure-Requests", "1")
	}

	// 大小写规范化不是必须的（Go 写出时统一 Canonical），但去掉
	// 调用方可能带入的重复/空值头，保持出站形态稳定。
	for k, vv := range h {
		var clean []string
		for _, v := range vv {
			if strings.TrimSpace(v) != "" {
				clean = append(clean, v)
			}
		}
		if len(clean) == 0 {
			delete(h, k)
		} else if len(clean) != len(vv) {
			h[k] = clean
		}
	}
}
