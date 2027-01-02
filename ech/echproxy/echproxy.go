// Package echproxy provides a reusable on-device DoH/ECH HTTP proxy for Android.
// Every valid target is resolved through DoH. Only targets that resolve entirely
// to Cloudflare AS13335 and publish their own HTTPS ECH record use ECH; all
// other targets use ordinary TLS over the DoH-resolved addresses.
//
// gomobile-exported surface (basic types only):
//
//	IsAs13335(doh, host) bool
//	Start(listen, target, echB64, doh, ipList, cachePath string, insecure bool) error
//	Stop() error
//	LastStatus() string
//	FetchTxt(doh, name) (string, error)
package echproxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

var androidCertPool *x509.CertPool
var androidCertPoolOnce sync.Once

const (
	// 2026-08-15: 20s→5s。移动宽带下不可达 CF IP 的 TCP connect 内核级
	// 超时通常 ~10s，20s 是二次重试的累积；串行试多个候选时 40s+ 才轮到
	// 可用 IP（用户实测每次请求卡 40s+）。5s 足够 TCP 往返判定失败。
	dialTimeout = 5 * time.Second
	// DoH 查询超时独立控制：网络差时 20s 太慢，5s 失败后走缓存或种子 IP 兜底。
	dohTimeout = 5 * time.Second
	// dohQuery 总预算：串行试多个 DoH 端点时封顶 12s，单端点尝试封顶
	// dohTimeout。旧逻辑总预算=单端点超时=5s，首个端点慢/挂即可吃光
	// 预算，后续网关端点根本试不到（2026-12-31 第三批包真机 DoH 全灭）。
	dohQueryBudget = 12 * time.Second
	// ECH 公钥配置缓存 5 小时:公钥轮换频率远低于此,期间连接直接用缓存握手,
	// 避免每次启动/换 host 都实时查 DoH。兜底配置(server retry_configs / 目标
	// 自身 ech= / operator fallback)同样缓存,失败后降级普通 TLS。
	publicECHCacheTTL = 5 * time.Hour
	// upstreamReqBudget 是单次上游请求的总预算:hostDialContext 里逐 IP
	// ECH 握手(5s/次)+强制刷新(DoH 拉新最坏 2×12s)+第二轮逐 IP 握手串行
	// 累加,加连接池排队,最坏可达 40s+(2027-01-01 晚间真机 req.fail
	// dur=40.5s 实测)。OkHttp callTimeout=75s、JS ky 超时 30s,三层预算
	// 错位时用户看到的只是长时间转圈后一个 timeout。用总预算 ctx 在
	// ServeHTTP 层封顶 20s:预算内正常路径(实时拉新成功)远在 15s 内,
	// 2027-01-01(292) 收紧 35s→20s：JS ky(echKy 30s / ao3Transport 45s) 与
	// OkHttp callTimeout 75s 均大于此值，Go 先回 502+stage 分类，JS 不再
	// 先抛 TimeoutError 把真实阶段吞掉；正常路径(缓存/快照/实时拉新成功)
	// 远在 15s 内，不受影响。
	// 超预算的病态串行重试被及时截断并回明确错误,不再吞掉整分钟。
	upstreamReqBudget = 20 * time.Second
	// coldStartBudget 是冷启动 transportForContext 的总预算：A/AAAA 解析与
	// ECH 实时拉新改为并行后，冷启动串行段理论最坏仍可达约 12s（DoH 总预算）
	// +12s（第二路 HTTPS 拉新）=24s，超过 warmup 20s 的 ky 超时（2027-01-01
	// 292 真机 warmup 31213ms 超时实测）。给冷启动阶段一个 15s 的独立预算：
	// 预算内实时拉新优先，耗尽立即用落盘缓存/内置快照兜底建 transport，
	// 首个真实请求在拨号层仍有 forced-refresh 自愈，绝不因拉新慢而断网。
	coldStartBudget = 15 * time.Second
)

var (
	mu          sync.Mutex
	server      *http.Server
	lastStatus  = "not started"
	configInfo  string   // where the ECH config came from
	dnsInfo     string   // how the upstream IPs were resolved
	shakeInfo   string   // last TLS handshake result (ECHAccepted=…)
	upstreamIPs []string // DoH-resolved upstream addresses, IPv4 first
	customIPs   []string // user-supplied edge IPs, tried before everything else
	fallbackECH []byte   // operator-published ECHConfigList for AS13335 targets

	// Per-host state for secondary targets (translation API, mirrors, …) reached
	// through the same proxy via the X-Ech-Target header.
	hostsMu    sync.Mutex
	hostConfs  = map[string]*hostConf{}
	activeDoH  string
	activeInse bool
	// primaryTarget 是 Start 传入的主目标（AO3）。它与子域一律视为
	// ECH 受保护域：ECH 未就绪/失败时绝不降级明文 SNI 普通 TLS，
	// 必须 fail-closed 并刷新 ECH 配置后重试（2026-12-31 真机日志定位）。
	primaryTarget string

	// cachePath 是 ECHConfigList 的磁盘缓存位置(5h TTL),由 Start 传入。
	// 首次从 cloudflare-ech.com / 目标 HTTPS ech= / server retry_configs 获取后
	// 落盘,后续连接直接读缓存握手,避免每次启动都实时查 DoH。
	cachePathMu sync.RWMutex
	cachePath   string
)

// logRing 是供 Android 诊断导出读取的最近事件环形缓冲（gomobile 无法直接
// 接 logcat）。noteLog 追加一条并保留时间戳；DrainLogs 取出并清空。
const logRingMax = 250

var (
	logRingMu sync.Mutex
	logRing   []string
)

func noteLog(format string, a ...any) {
	s := time.Now().Format("15:04:05") + " " + fmt.Sprintf(format, a...)
	logRingMu.Lock()
	logRing = append(logRing, s)
	if len(logRing) > logRingMax {
		logRing = logRing[len(logRing)-logRingMax:]
	}
	logRingMu.Unlock()
	log.Printf("echproxy: %s", s)
}

// DrainLogs 返回并清空 Go 侧内部事件日志（供诊断导出）。
func DrainLogs() string {
	logRingMu.Lock()
	out := strings.Join(logRing, "\n")
	// 保留最近 50 行供诊断导出兜底：SnapshotLogs 正常时导出走拷贝不清，
	// 此处保留尾部避免 JS 每 5s drain 把导出要读的段彻底清空（292 真机
	// 导出 Go 内部日志为空的直接原因之一）。远程上报仍是增量 drain。
	if len(logRing) > 50 {
		logRing = append([]string(nil), logRing[len(logRing)-50:]...)
	} else {
		logRing = nil
	}
	logRingMu.Unlock()
	return out
}

// SnapshotLogs 返回 Go 侧内部事件日志的拷贝但不清空（供诊断导出）。
// echKy.js 每 5s 调 DrainLogs 把日志拉走上报远程日志，导出时再 DrainLogs
// 常常已空（2026-12-31 真机诊断「Go proxy 内部日志为空」根因之一）。
// 导出走 SnapshotLogs，远程上报继续走 DrainLogs，互不影响。
func SnapshotLogs() string {
	logRingMu.Lock()
	defer logRingMu.Unlock()
	return strings.Join(logRing, "\n")
}

// cookieJar 是代理的会话 cookie 容器(每个 Start 重建)。提升为包级变量,
// 以便 ClearSessionCookies 在不重启代理的前提下清掉 AO3 会话 cookie、
// 保留 cf_clearance —— 重启整个代理会连 cf_clearance 一起丢,导致
// Cloudflare 验证无限循环。
//
// 2026-08-13 实测(JarInfo):AO3 经代理存的 session cookie 形状是
// host-only + path=""(空路径)。Go cookiejar 的删除标记(SetCookies +
// MaxAge=-1)会算默认 path="/",与存的 path="" 形成不同 key,永远匹配
// 不上 → session 删不掉 → AO3 一直 302 到 /users/xxx。修复:不再用
// 删除标记,直接**整体替换 jar**(newCookieJar)清空一切 cookie,并同步
// 更新 proxyClient.Jar 的引用。
var (
	cookieJarMu sync.Mutex
	cookieJar   *cookiejar.Jar
	proxyClient *http.Client
)

// newCookieJar 新建 jar 并替换包级引用(Start 时调用)。
func newCookieJar() *cookiejar.Jar {
	jar, _ := cookiejar.New(nil)
	cookieJarMu.Lock()
	cookieJar = jar
	cookieJarMu.Unlock()
	return jar
}

// ClearSessionCookies 只清除 AO3 的会话 cookie(_otwarchive_session /
// user_credentials),保留 cf_clearance。登录重试时 AO3 不再 302 到
// 用户主页(否则 WebView 验证窗口永不弹出),且不会把用户刚完成的
// Cloudflare 验证作废。
//
// 注意(2026-08-13 实测):AO3 的 session cookie 是 Domain=.archiveofourown.org
// 的 domain cookie。Go cookiejar 删除时 domain 必须精确匹配——只传
// host-only 删除 cookie(无 Domain 属性)匹配不上,删不掉,导致 AO3 一直
// 判定"已登录"302 到 /users/xxx。因此对每个域名同时用 host-only 和
// domain(带前导点)两种形式发删除标记。
//
// 2026-08-13 二次加强:http.Client 把响应 Set-Cookie 存进 jar 时,host-only
// cookie 的域 = 请求 URL 的 host。代理转发一律用 archiveofourown.org,
// 但为绝对稳妥,删除标记覆盖 http/https × 4 个 host(含 127.0.0.1/localhost)
// × host-only/domain 两种形式,穷尽所有可能存法。
//
// 2026-08-13 三次加强:cf_clearance 也必须删。实测发现 ky.get 首次命中
// CF challenge 时,CF 返回 challenge 页会 Set-Cookie 一个**未完成**的
// cf_clearance;WebView 再加载时带着它 → CF 判定"已给过验证"直接放行 →
// 返回登录表单而非验证界面 → 验证窗口永不弹出,POST 却仍被拦 → 死循环。
// 删掉 cf_clearance 让 WebView 从零开始,CF 才会真正弹验证;完成后新的
// cf_clearance 写入 jar 才对后续 POST 有效。
//
// 2026-08-13 四次加强(最终形态):不再逐个发删除标记 —— JarInfo 实测
// 显示 session cookie 是 path=""(空路径)的 host-only cookie,删除标记的
// 默认 path="/" 匹配不上,删不掉。直接整体替换 jar 清空**一切** cookie
// (session + cf_clearance + __cf_bm 等),并同步 proxyClient.Jar 引用,
// 保证后续请求用新 jar。WebView 从零开始加载,CF 才会真正渲染验证界面。
func ClearSessionCookies() {
	cookieJarMu.Lock()
	defer cookieJarMu.Unlock()
	if cookieJar == nil {
		return
	}
	// 整体替换 jar:清空所有 cookie,不依赖任何删除标记的 key 匹配。
	newJar, _ := cookiejar.New(nil)
	cookieJar = newJar
	if proxyClient != nil {
		proxyClient.Jar = newJar
	}
}

// JarInfo 返回代理 cookie jar 当前内容的摘要(诊断用,通过 JS bridge 打到
// 调试日志,方便定位"jar 里 session 清不掉"这类问题)。
func JarInfo() string {
	cookieJarMu.Lock()
	defer cookieJarMu.Unlock()
	if cookieJar == nil {
		return "jar: nil"
	}
	var b strings.Builder
	hosts := []string{"archiveofourown.org", "www.archiveofourown.org", "127.0.0.1", "localhost"}
	schemes := []string{"https", "http"}
	for _, scheme := range schemes {
		for _, host := range hosts {
			u := &url.URL{Scheme: scheme, Host: host}
			cks := cookieJar.Cookies(u)
			if len(cks) == 0 {
				continue
			}
			fmt.Fprintf(&b, "[%s://%s] %d cookie(s)\n", scheme, host, len(cks))
			for _, c := range cks {
				v := c.Value
				// session cookie 值必须完整打印：交互式登录从 jarInfo 文本
				// 提取 _otwarchive_session 作为登录态；截断 24 字符会存进
				// 无效 session → validateCookie 失败 → 无限重新登录。
				if len(v) > 24 && c.Name != "_otwarchive_session" {
					v = v[:24] + "..."
				}
				fmt.Fprintf(&b, "  %s=%q domain=%q path=%q secure=%v maxAge=%d\n",
					c.Name, v, c.Domain, c.Path, c.Secure, c.MaxAge)
			}
		}
	}
	if b.Len() == 0 {
		return "jar: empty"
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// hostConf caches what we learned about a secondary upstream: its DoH-resolved
// addresses and its ECH config (absent for servers that don't offer ECH).
type hostConf struct {
	// echMu 保护 ech 的并发读写：hostDialContext 的 tryRound 会在多条
	// 并发首连上同时更新 hc.ech（retry_configs/refresh），此前无锁读写
	// 存在竞态窗口（2027-01-01 稳定性审计）。
	echMu     sync.RWMutex
	ips       []string
	ech       []byte
	echSource string
	as13335   bool
	transport http.RoundTripper
	// blockedMu/blockedIP：Edge IP Restricted 的逐 IP 冷却表（host:port -> 到期时间）。
	// 2027-01-02 真机诊断实锤：同一会话在 104.20.9.2 上 200、轮到优选兜底 IP
	// 108.162.192.92 时全部 403 Edge IP Restricted 且被连接池复用反复重试同一坏 IP。
	// 冷却期内拨号跳过该 IP；全部候选都在冷却时放行最早到期的一个，避免断网。
	blockedMu sync.Mutex
	blockedIP map[string]time.Time
	lastDial  string // 最近一次 ECH 握手成功的对端 host:port（受限定位用）
}

func (hc *hostConf) getECH() []byte {
	hc.echMu.RLock()
	defer hc.echMu.RUnlock()
	return append([]byte(nil), hc.ech...)
}

func (hc *hostConf) setECH(b []byte) {
	hc.echMu.Lock()
	hc.ech = append([]byte(nil), b...)
	hc.echMu.Unlock()
}

func (hc *hostConf) getECHSource() string {
	hc.echMu.RLock()
	defer hc.echMu.RUnlock()
	return hc.echSource
}

func (hc *hostConf) setECHSource(source string) {
	hc.echMu.Lock()
	hc.echSource = source
	hc.echMu.Unlock()
}

// edgeBlockTTL 是 Edge IP Restricted 命中后的冷却时长。受限是逐边缘 IP 的
// 策略拒绝（与 ECH 配置无关），冷却半小时后允许再探一次，避免永久拉黑。
const edgeBlockTTL = 30 * time.Minute

// blockEdgeIP 把 addr（host:port 形式）加入本 host 的冷却表。
func (hc *hostConf) blockEdgeIP(addr string) {
	hc.blockedMu.Lock()
	if hc.blockedIP == nil {
		hc.blockedIP = map[string]time.Time{}
	}
	hc.blockedIP[addr] = time.Now().Add(edgeBlockTTL)
	hc.blockedMu.Unlock()
	noteLog("edge_restricted ip=%s cooled for %v", addr, edgeBlockTTL)
}

// filterBlocked 从候选里剔除冷却中的 IP；全部被冷却时只保留最早到期的一个
// （fail-open 到可达性优先于冷却，绝不因冷却把自己断网）。
func (hc *hostConf) filterBlocked(cands []string) []string {
	hc.blockedMu.Lock()
	defer hc.blockedMu.Unlock()
	if len(hc.blockedIP) == 0 || len(cands) <= 1 {
		return cands
	}
	now := time.Now()
	kept := make([]string, 0, len(cands))
	var soonest string
	var soonestUntil time.Time
	for _, c := range cands {
		until, blocked := hc.blockedIP[c]
		if !blocked || now.After(until) {
			kept = append(kept, c)
			continue
		}
		if soonest == "" || until.Before(soonestUntil) {
			soonest, soonestUntil = c, until
		}
	}
	if len(kept) == 0 && soonest != "" {
		return []string{soonest}
	}
	return kept
}

// lastDialedIP 返回本 host 最近一次成功握手的对端（host:port），供响应层
// 在 Edge Restricted 时定位要冷却的 IP。
func (hc *hostConf) lastDialedIP() string {
	hc.blockedMu.Lock()
	defer hc.blockedMu.Unlock()
	return hc.lastDial
}

func (hc *hostConf) setLastDialedIP(addr string) {
	hc.blockedMu.Lock()
	hc.lastDial = addr
	hc.blockedMu.Unlock()
}

// hostConfFor 按主机名取已缓存的 hostConf（无则 nil）；供无 hc 引用的
// 拨号辅助函数（如 plainTLSHandshake）回写最近对端 IP。
func hostConfFor(host string) (*hostConf, bool) {
	hostsMu.Lock()
	defer hostsMu.Unlock()
	hc, ok := hostConfs[host]
	return hc, ok
}

// echRefreshMu 是 ECH 配置拉取的单航班信号量。用 channel 而不是
// sync.Mutex，使等待者可以遵循请求 context 的取消/截止时间。
var echRefreshMu = make(chan struct{}, 1)

func setStatus(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	mu.Lock()
	lastStatus = s
	mu.Unlock()
	noteLog("%s", s)
}

func setConfigInfo(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	mu.Lock()
	configInfo = s
	mu.Unlock()
	noteLog("config %s", s)
}

func setDNSInfo(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	mu.Lock()
	dnsInfo = s
	mu.Unlock()
	noteLog("dns %s", s)
}

func setShakeInfo(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	mu.Lock()
	shakeInfo = s
	mu.Unlock()
	noteLog("handshake %s", s)
}

// LastStatus returns a multi-line summary: ECH config source, DNS resolution,
// last handshake result (look for ECHAccepted=true), and the latest status line.
func LastStatus() string {
	mu.Lock()
	defer mu.Unlock()
	out := "config: " + orNone(configInfo) + "\n"
	out += "dns: " + orNone(dnsInfo) + "\n"
	if shakeInfo != "" {
		out += "handshake: " + shakeInfo + "\n"
	} else {
		out += "handshake: (none yet)\n"
	}
	out += "last: " + lastStatus
	return out
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// Start binds a reverse proxy on `listen` that forwards to https://`target`
// over ECH, then serves in a background goroutine.
//
// ipList is an optional comma-separated list of upstream edge IPs to use
// instead of DNS (e.g. hand-picked fast Cloudflare IPs). Because Cloudflare is
// anycast, any edge IP serves the site — the SNI and the ECH config are
// unaffected, so a custom IP changes only the route, never the encryption.
// IsAs13335 resolves host through the configured DoH endpoints and returns true
// only when it has at least one answer and every returned IP is in Cloudflare
// AS13335. It performs no system-DNS fallback, so a failed/ambiguous lookup does
// not accidentally route a host through the ECH proxy.
// loadAndroidCertPool accepts both Android hashed DER certificates and PEM
// bundles. CGO-free Go binaries do not reliably inherit Android's trust store.
func loadAndroidCertPool() *x509.CertPool {
	androidCertPoolOnce.Do(func() {
		pool := x509.NewCertPool()
		loaded := 0
		for _, dir := range []string{
			"/system/etc/security/cacerts",
			"/apex/com.android.conscrypt/cacerts",
			"/system/etc/security/cacerts_google",
			"/data/misc/user/0/cacerts-added",
		} {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
				if err != nil {
					continue
				}
				if cert, err := x509.ParseCertificate(data); err == nil {
					pool.AddCert(cert)
					loaded++
				} else if pool.AppendCertsFromPEM(data) {
					loaded++
				}
			}
		}
		if loaded > 0 {
			androidCertPool = pool
		}
	})
	return androidCertPool
}

func IsAs13335(doh, host string) bool {
	if !isTargetHost(host) {
		return false
	}
	ips, err := resolveViaDoH(host, doh)
	if err != nil || len(ips) == 0 {
		return false
	}
	return allCloudflareAS13335(ips)
}

// HasECH reports whether the target publishes its own HTTPS ECH configuration.
// It is independent from AS qualification: callers use ordinary DoH resolution
// for hosts that are not ECH-capable.
func HasECH(doh, host string) bool {
	if !isTargetHost(host) {
		return false
	}
	config, err := fetchECHViaDoH(host, doh)
	return err == nil && len(config) > 0
}

// Resolve returns DoH-resolved A/AAAA addresses as a comma-separated string
// for gomobile callers. It never falls back to Android/system DNS.
func Resolve(doh, host string) (string, error) {
	if !isTargetHost(host) {
		return "", errors.New("invalid target host")
	}
	ips, err := resolveViaDoH(host, doh)
	if err != nil {
		return "", err
	}
	return strings.Join(ips, ","), nil
}

// isCloudflareAS13335 checks the published IPv4 and IPv6 CIDRs assigned to
// Cloudflare's AS13335. The list is intentionally conservative: unknown
// addresses are treated as non-AS13335 and stay on Mihon's regular route.
func isCloudflareAS13335(value string) bool {
	ip := net.ParseIP(value)
	if ip == nil {
		return false
	}
	for _, cidr := range cloudflareAS13335CIDRs {
		_, network, _ := net.ParseCIDR(cidr)
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func allCloudflareAS13335(ips []string) bool {
	if len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if !isCloudflareAS13335(ip) {
			return false
		}
	}
	return true
}

var cloudflareAS13335CIDRs = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

func Start(listen, target, echB64, doh, ipList, cpArg string, insecure bool) error {
	mu.Lock()
	if server != nil {
		mu.Unlock()
		return errors.New("echproxy already running")
	}
	mu.Unlock()

	// Generic mode: each requested host is resolved lazily. echB64 is an
	// operator-published fallback ECHConfigList for AS13335 targets whose own
	// HTTPS record has no ech= parameter.
	hostsMu.Lock()
	primaryTarget = strings.ToLower(strings.TrimSpace(target))
	hostsMu.Unlock()
	cachePathMu.Lock()
	cachePath = cpArg
	cachePathMu.Unlock()
	fallback := []byte(nil)
	if strings.TrimSpace(echB64) != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(echB64))
		if err != nil || len(decoded) == 0 {
			return fmt.Errorf("invalid fallback ECHConfigList: %w", err)
		}
		fallback = decoded
	}

	custom := make([]string, 0)
	seenIP := make(map[string]bool)
	for _, ip := range parseIPList(ipList) {
		if isCloudflareAS13335(ip) {
			seenIP[ip] = true
			custom = append(custom, ip)
		}
	}
	// ⚠️ 2026-08-15 移除 DoH 端点 IP 并入：162.159.36.x(Gateway 段)不是
	// 目标域官方段。实测(05:24 日志): CO3 并发 dial 时 Gateway 段延迟低
	// 胜出 → AO3 返回 CF 1034(Edge IP Restricted)——同一天 Han1meViewer
	// 用同一官方 IP 104.17.48.226 稳定 200。结论：只连目标域官方段
	// (远程配置 IP + 优选同段), 不连 Gateway 段。
	mu.Lock()
	customIPs = custom
	fallbackECH = fallback
	upstreamIPs = nil
	mu.Unlock()
	if len(custom) > 0 {
		setDNSInfo("per-host DoH; ECH only for AS13335-qualified hosts; %d official-segment edge IP(s)", len(custom))
	} else {
		setDNSInfo("per-host DoH; ECH only for AS13335-qualified hosts")
	}

	// 2026-08-15 CF IP 三阶段优选（用户方案）：
	// 有缓存(12h)立即返回；无缓存 → 采样50不同网段 + TCP延迟排序2s
	// top10 → speed.cloudflare.com 下载测速8s top3 → 写缓存。
	// 同步执行：启动即绑定最快 IP（"不再乱跳"），总耗时 ≤10s。
	// ⚠️ 2026-08-15 实测修正：优选 IP 只能作兜底，不能前置！04:06 日志
	// 优选 IP 前置后 403 复现，而 00:52/01:26 用远程配置官方 IP 一直
	// 200 —— CF 风控信誉机制盯上大众优选段 IP（自选 IP 被标记的几率
	// 远高于官方解析 IP）。候选顺序：官方解析 IP 优先，优选 IP 殿后。
	// 2027-01-02 纠正：优选种子改回用户原方案 wto.org（经 DoH 解析、
	// AS13335 才采用、只在种子 /24 内采样），禁止全 AS13335 随机采样
	// （108.162.192.92 受限 IP 即全段随机命中专用段所致）。顺序不变：
	// 官方解析 IP 优先，wto.org 优选 IP 殿后。此时 activeDoH 尚未赋值
	// （在下方），故把入参 doh 直接传给优选（空则 defaultDoH 兜底）。
	fastStart := time.Now()
	fastIPs := optimizeFastIPs(cpArg, doh)
	if len(fastIPs) > 0 {
		mu.Lock()
		seen := make(map[string]bool, len(customIPs)+len(fastIPs))
		fresh := make([]string, 0, len(customIPs)+len(fastIPs))
		// 1) 官方解析 IP（远程配置）优先 —— 信誉高，403 概率低
		for _, ip := range customIPs {
			if !seen[ip] {
				seen[ip] = true
				fresh = append(fresh, ip)
			}
		}
		// 2) wto.org 优选 IP 殿后 —— 官方 IP 失败（被墙/超时）时兜底
		for _, ip := range fastIPs {
			if !seen[ip] && isCloudflareAS13335(ip) {
				seen[ip] = true
				fresh = append(fresh, ip)
			}
		}
		customIPs = fresh
		mu.Unlock()
		setDNSInfo("preferred IP scan seed=wto.org: %d fallback edge IPs appended: %v (took %v)", len(fastIPs), fastIPs, time.Since(fastStart))
		noteLog("preferred IP scan done in %v seed=wto.org: %v", time.Since(fastStart), fastIPs)
	} else {
		noteLog("preferred IP scan: none seed=wto.org (took %v)", time.Since(fastStart))
	}

	// Remember the settings so every requested host can be resolved the same way.
	hostsMu.Lock()
	// 空 doh 兜底默认端点(见 defaultDoH):安卓原生空参启动(MainApplication/
	// OkHttp 工厂自愈/前台恢复)必须自带拉新能力,否则 activeDoH 为空时
	// 实时拉取 ECH 配置永远失败。JS 显式传入的非空 doh 优先,不覆盖。
	effDoH := strings.TrimSpace(doh)
	if effDoH == "" {
		effDoH = defaultDoH
	}
	activeDoH, activeInse = effDoH, insecure
	hostConfs = map[string]*hostConf{}
	hostsMu.Unlock()

	jar := newCookieJar()
	client := &http.Client{
		Transport: &hostRouter{},
		Jar:       jar,
		Timeout:   60 * time.Second,
		// 跟随重定向(2027-01-01 晚间真机实测):此前 ErrUseLastResponse 把
		// 全部 3xx 原样回给 JS,JS/ky 默认不跟随 → 浏览页拿到 301 空响应体
		// 解析出 0 部作品。Go http.Client 默认跟随至多 10 跳;cookie jar
		// 会在跳间正确携带/保存,Location 改写在最终响应层统一做。
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}
	cookieJarMu.Lock()
	proxyClient = client
	cookieJarMu.Unlock()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listen, err)
	}

	srv := &http.Server{Handler: &proxyHandler{target: target, client: client}}
	mu.Lock()
	server = srv
	mu.Unlock()

	setStatus("generic ECH proxy listening on http://%s", listen)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			setStatus("server stopped: %v", err)
		}
		mu.Lock()
		server = nil
		mu.Unlock()
	}()
	return nil
}

// Stop shuts the proxy down. Safe to call when not running.
func Stop() error {
	mu.Lock()
	srv := server
	server = nil
	mu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	setStatus("stopping")
	return srv.Shutdown(ctx)
}

// --- reverse proxy handler ------------------------------------------------

type proxyHandler struct {
	target string
	client *http.Client
}

var hopByHop = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true,
	"Proxy-Authenticate": true, "Proxy-Authorization": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

func (h *proxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 请求耗时起点（诊断用：区分握手慢 vs 传输慢）
	reqStart := time.Now()
	// X-Ech-Target lets the app route other hosts (e.g. a translation API)
	// through the same DoH + ECH path instead of the poisoned system resolver.
	target := h.target
	if t := strings.TrimSpace(r.Header.Get("X-Ech-Target")); t != "" {
		if !isTargetHost(t) {
			http.Error(w, "echproxy: invalid target host", http.StatusBadRequest)
			return
		}
		target = strings.ToLower(t)
	}

	outURL := &url.URL{Scheme: "https", Host: target, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	// 单次上游总预算(见 upstreamReqBudget):把逐 IP 握手+强制刷新+第二轮
	// 握手的串行累加封顶,避免 40s+ 的病态长请求吞掉 JS 层 30s 超时后
	// 只剩一句 timeout;预算耗尽时错误文本含 deadline exceeded,
	// req.fail 会分类为 stage=timeout,JS 侧也能拿到明确失败。
	upCtx, upCancel := context.WithTimeout(r.Context(), upstreamReqBudget)
	defer upCancel()
	// 请求体先整读进内存：Edge IP Restricted 换 IP 重试时需要重放同一 body
	//（流式 Body 只能消费一次）。业务请求体都很小（登录/kudo 表单），整读
	// 安全；超过上限的流式大上传直接拒绝重放能力（retriable=false）。
	var bodyBytes []byte
	retriable := r.Body == nil || r.ContentLength == 0
	if r.Body != nil && r.ContentLength != 0 {
		b, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if rerr != nil || int64(len(b)) > 1<<20 {
			http.Error(w, "echproxy: request body too large", http.StatusBadGateway)
			return
		}
		bodyBytes = b
		retriable = true
	}
	newReq := func() (*http.Request, error) {
		var body io.Reader
		if bodyBytes != nil {
			body = bytes.NewReader(bodyBytes)
		}
		nr, nerr := http.NewRequestWithContext(upCtx, r.Method, outURL.String(), body)
		if nerr != nil {
			return nil, nerr
		}
		for k, vv := range r.Header {
			if hopByHop[k] || k == "Host" || k == "X-Ech-Target" {
				continue
			}
			for _, v := range vv {
				nr.Header.Add(k, v)
			}
		}
		nr.Host = target
		// 应用层域名改写与指纹归一化收进工厂：重试请求必须与首发完全一致
		//（Referer/Origin 泄漏 127.0.0.1 会被 AO3 服务端拒绝登录）。
		if v := nr.Header.Get("Referer"); v != "" {
			if u, err := url.Parse(v); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
				u.Scheme = "https"
				u.Host = target
				nr.Header.Set("Referer", u.String())
			}
		}
		if v := nr.Header.Get("Origin"); v != "" {
			if u, err := url.Parse(v); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
				u.Scheme = "https"
				u.Host = target
				nr.Header.Set("Origin", u.String())
			}
		}
		normalizeBrowserHeaders(nr)
		return nr, nil
	}
	req, err := newReq()
	if err != nil {
		http.Error(w, "echproxy: bad request: "+err.Error(), http.StatusBadGateway)
		return
	}

	resp, err := h.client.Do(req)
	if err != nil {
		// 分类日志（2027-01-01 稳定性审计）：偶发打不开时导出需能直接区分
		// 失败阶段。按错误文本归类：超时/取消/重置/ECH握手/上游5xx透传。
		stage := "transport"
		em := err.Error()
		switch {
		case strings.Contains(em, "context deadline exceeded") || strings.Contains(em, "Timeout") || strings.Contains(em, "timeout"):
			stage = "timeout"
		case strings.Contains(em, "context canceled"):
			stage = "canceled"
		case strings.Contains(em, "ECH") || strings.Contains(em, "ech"):
			stage = "ech_handshake"
		case strings.Contains(em, "connection reset") || strings.Contains(em, "broken pipe") || strings.Contains(em, "EOF"):
			stage = "conn_reset"
		case strings.Contains(em, "dial") || strings.Contains(em, "connect"):
			stage = "dial"
		}
		noteLog("req.fail stage=%s method=%s path=%s dur=%v err=%v", stage, r.Method, r.URL.Path, time.Since(reqStart), err)
		setStatus("upstream error %s %s: %v", r.Method, r.URL.Path, err)
		http.Error(w, "echproxy: upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// 处理耗时诊断（2026-08-15）：移动宽带吞吐极低(实测 13.8KB/s)，
	// 大页面下载慢 → 打每请求总耗时到状态栏，日志定位是握手慢还是传输慢。
	setStatus("req %s %s → %d in %v", r.Method, r.URL.Path, resp.StatusCode, time.Since(reqStart))
	// 上游 5xx（525/502/503 等边缘错误）单独分类：这类错误经 ECH 透传到达
	// 时说明握手已成功、是边缘/源站侧问题，与本地链路失败区分开看。
	if resp.StatusCode >= 500 {
		noteLog("req.upstream5xx status=%d method=%s path=%s dur=%v", resp.StatusCode, r.Method, r.URL.Path, time.Since(reqStart))
	}
	// 403 诊断：CF challenge / 风控 / 其他？把响应体前 500 字节打进状态，
	// 下次再 403 直接从日志看出是哪类拦截（challenge-platform=CF 验证页）。
	// 2027-01-02 补强：同时记关键响应头（cf-ray/cf-mitigated/retry-after/server），
	// 区分挑战页（cf-mitigated: challenge）、限流/边缘拒绝（cf-ray 在场）、
	// 源站路径拒绝（PLAIN）三类；仍只记头值与 body 前 500 字节特征，
	// 不记 cookie/正文。marker 增加 Just a moment/Attention Required 识别，
	// 与 echKy.js 的分类口径保持一致。
	// 同日再补：Edge IP Restricted 是逐边缘 IP 拒绝（非人机挑战），命中后
	// 拉黑该 IP 并换连接在总预算内重试（见下方重试段），不再原样透传 403
	// 让上层对同一坏 IP 反复重试；其余 403 仍原样透传，只记诊断。
	edgeRestricted := false
	if resp.StatusCode == 403 {
		head := make([]byte, 500)
		n, _ := io.ReadFull(resp.Body, head)
		marker := ""
		body := string(head[:n])
		switch {
		case strings.Contains(body, "challenge-platform") || strings.Contains(body, "_cf_chl_opt") ||
			strings.Contains(body, "Just a moment") || strings.Contains(body, "Attention Required"):
			marker = "CF_CHALLENGE"
		case isEdgeRestricted(body):
			marker = "EDGE_RESTRICTED"
			edgeRestricted = true
		case strings.Contains(body, "cf-error-details") || strings.Contains(body, "cf-ray"):
			marker = "CF_ERROR_PAGE"
		default:
			marker = "PLAIN"
		}
		setStatus("403 %s %s (%s) cf-ray=%q cf-mitigated=%q retry-after=%q server=%q body500=%q",
			r.Method, r.URL.Path, marker,
			resp.Header.Get("Cf-Ray"), resp.Header.Get("Cf-Mitigated"),
			resp.Header.Get("Retry-After"), resp.Header.Get("Server"), body)
		// 前 500 字节已读出做标记：普通 403 透传前必须拼回，否则
		// 上层拿到的是截断响应体（Edge Restricted 重试段会关掉
		// 原 resp，不受影响）。
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head[:n]), resp.Body))
		if edgeRestricted && retriable {
			// 定位肇事 IP：本 host 最近一次握手成功的对端；取不到则跳过拉黑
			// 只关池换连接（新连接仍会走冷却后的候选）。
			if hc, ok := hostConfFor(target); ok {
				if bad := hc.lastDialedIP(); bad != "" {
					hc.blockEdgeIP(bad)
					noteLog("req.edge_restricted stage=edge_restricted method=%s path=%s ip=%s", r.Method, r.URL.Path, bad)
				}
				// 淘汰连接池：关掉该 host 的空闲连接，强制下一请求重新拨号
				// 到未冷却的 IP；不清池则旧连接会被复用继续撞同一受限 IP。
				if ht, ok2 := hc.transport.(*hostTransport); ok2 {
					ht.h1.CloseIdleConnections()
					ht.h2.CloseIdleConnections()
				}
			}
			resp.Body.Close()
			// 换 IP 重试：新请求经 hostDialContext 时 filterBlocked 已跳过
			// 冷却 IP。最多再试 2 次（总预算 20s 内，第二次命中直接透传）。
			// 注意：resp 在此关闭后由重试结果接管，成功恢复时不再 defer
			// 重复关闭（透传段统一收尾）；全部重试失败/耗尽才走下方报错。
			for attempt := 1; attempt <= 2; attempt++ {
				if upCtx.Err() != nil {
					break
				}
				req2, nerr := newReq()
				if nerr != nil {
					break
				}
				resp2, derr := h.client.Do(req2)
				if derr != nil {
					noteLog("req.edge_restricted_retry_fail attempt=%d err=%v", attempt, derr)
					break
				}
				if resp2.StatusCode == 403 {
					head2 := make([]byte, 500)
					n2, _ := io.ReadFull(resp2.Body, head2)
					if isEdgeRestricted(string(head2[:n2])) {
						// 又撞受限 IP：继续拉黑并换下一个（预算内）。
						if hc, ok := hostConfFor(target); ok {
							if bad := hc.lastDialedIP(); bad != "" {
								hc.blockEdgeIP(bad)
							}
							if ht, ok2 := hc.transport.(*hostTransport); ok2 {
								ht.h1.CloseIdleConnections()
								ht.h2.CloseIdleConnections()
							}
						}
						resp2.Body.Close()
						continue
					}
					// 非受限 403：把已读的 500 字节拼回 body 透传，不丢数据。
					resp2.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head2[:n2]), resp2.Body))
				}
				resp = resp2
				edgeRestricted = false
				noteLog("req.edge_restricted_recovered attempt=%d status=%d dur=%v", attempt, resp.StatusCode, time.Since(reqStart))
				break
			}
			if edgeRestricted {
				// 重试耗尽仍受限：回 502 + stage=edge_restricted 明确错误
				//（上层 ky 抛错后 requestManager 显示该原因，诊断可定位），
				// 不再把上游 403 原样透传让 JS 对同一会话反复重试；连接池
				// 已关、坏 IP 已冷却，下一次用户重试会走新 IP。
				if resp != nil && resp.Body != nil {
					resp.Body.Close()
				}
				noteLog("req.fail stage=edge_restricted method=%s path=%s dur=%v", r.Method, r.URL.Path, time.Since(reqStart))
				http.Error(w, "echproxy: upstream error: edge_restricted (all candidate IPs refused)", http.StatusBadGateway)
				return
			}
		}
	}

	if loc := resp.Header.Get("Location"); loc != "" {
		resp.Header.Set("Location", rewriteLocation(loc, target))
	}
	for k, vv := range resp.Header {
		if hopByHop[k] {
			continue
		}
		if resp.Uncompressed && (k == "Content-Encoding" || k == "Content-Length") {
			continue
		}
		if k == "Set-Cookie" {
			// WebView 页面 origin 是 http://127.0.0.1:<port>(代理地址),而
			// AO3/CF 的 Set-Cookie 带 Domain=archiveofourown.org + Secure
			// (+SameSite=None 必须配 Secure)→ 浏览器按跨域拒收 / Secure
			// cookie 不在 http 页面发送 → cf_clearance/session 进不了
			// WebView → 登录 POST 无验证凭据 → AO3 302 auth_error(2026-08-13
			// playwright 代理实测)。改写: 去掉 Domain(host-only 按 127.0.0.1
			// 存) + 去掉 Secure + SameSite=None→Lax。Go jar 不受影响: jar 在
			// client.Do 内部已按原始 Set-Cookie 存好(archiveofourown.org 域)。
			for _, v := range vv {
				w.Header().Add(k, rewriteCookieForWebView(v))
			}
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	// AO3 前端反钓鱼 JS 检查 location.hostname(代理下是 127.0.0.1)会插入
	// proxy-notice 警告横幅。注入官方代理后门 cookie proxy_notice=0:
	// 前端检测到该 cookie 直接放行(playwright 实测: 有 cookie 无警告、
	// 表单不禁用)。host-only 无 Domain → 按 127.0.0.1 域存,WebView 可收。
	// 仅当上游响应没带该 cookie 时注入,避免覆盖用户已有值。
	if !cookieContains(w.Header().Values("Set-Cookie"), "proxy_notice") {
		w.Header().Add("Set-Cookie", "proxy_notice=0; Path=/")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// isEdgeRestricted 判断 403 响应体是否为 Cloudflare 的逐边缘 IP 拒绝页
// （标题 "Edge IP Restricted | <host> | Cloudflare"）。2027-01-02 真机诊断
// 实锤：同一会话同 ECH 配置在 104.20.9.2 上 200、优选兜底 IP
// 108.162.192.92 上全部 403 该页——是逐 IP 拒绝而非人机挑战（无
// challenge-platform 标记），换 IP 即可恢复，刷新 ECH 无意义。
func isEdgeRestricted(body string) bool {
	return strings.Contains(body, "Edge IP Restricted")
}

func cookieContains(cookies []string, name string) bool {
	for _, c := range cookies {
		if strings.HasPrefix(strings.TrimSpace(c), name+"=") {
			return true
		}
	}
	return false
}

// rewriteCookieForWebView 把上游 Set-Cookie 改写成 WebView(127.0.0.1 页面)
// 能收能发的形式: 去掉 Domain(host-only,按页面域 127.0.0.1 存)、去掉
// Secure、SameSite=None→Lax(SameSite=None 强制要求 Secure,不改成 http
// 页面会拒收)。值/Expires/Max-Age/Path/HttpOnly 保留。
func rewriteCookieForWebView(sc string) string {
	reDomain := regexp.MustCompile(`(?i);\s*Domain=[^;]*`)
	reSecure := regexp.MustCompile(`(?i);\s*Secure\b`)
	reSameSite := regexp.MustCompile(`(?i);\s*SameSite=None`)
	sc = reDomain.ReplaceAllString(sc, "")
	sc = reSecure.ReplaceAllString(sc, "")
	sc = reSameSite.ReplaceAllString(sc, "; SameSite=Lax")
	return sc
}

// isTargetHost accepts DNS host names only. The header is intentionally not a
// general URL/authority escape hatch: ports, paths, userinfo, IP literals, and
// malformed names would bypass the per-host TLS/DNS routing assumptions.
func isTargetHost(value string) bool {
	if value == "" || len(value) > 253 || net.ParseIP(value) != nil || strings.ContainsAny(value, "/:@?#\\") {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(value, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
				return false
			}
		}
	}
	return true
}

func rewriteLocation(loc, target string) string {
	u, err := url.Parse(loc)
	if err != nil {
		return loc
	}
	if u.Host == target || u.Host == "www."+target {
		u.Scheme, u.Host = "", ""
		return u.String()
	}
	return loc
}

// --- multi-host routing ---------------------------------------------------

// hostRouter sends each request through a transport built for its own hostname.
// The primary target keeps the transport built at Start(); any other host gets
// one created on demand (DoH-resolved addresses, ECH when the server offers it).
type hostRouter struct{}

func (hr *hostRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Hostname()
	if host == "" {
		return nil, errors.New("missing target host")
	}
	t, err := transportForContext(req.Context(), host)
	if err != nil {
		return nil, err
	}
	return t.RoundTrip(req)
}

// transportFor lazily builds (and caches) a transport for a secondary host.
func transportFor(host string) (http.RoundTripper, error) {
	return transportForContext(context.Background(), host)
}

// transportBuildMu 是冷启动建 transport 的进程内单航班：首轮并发请求
// (warmup + 浏览页 + WebView 子资源) 同时到达时只有一个 goroutine 真正
// 执行 DoH 解析 + ECH 拉新，其余等待复用同一结果。旧逻辑无锁，N 个请求
// 各自串行跑一遍冷启动（各占一份 DoH 预算与单航班刷新锁），是 292 真机
// “加载特别慢” 的结构性放大器之一（2027-01-01）。
var transportBuildMu = make(chan struct{}, 1)

func transportForContext(ctx context.Context, host string) (http.RoundTripper, error) {
	// 单航班等待可取消：请求 ctx 取消时立即返回，不陪冷启动等满。
	select {
	case transportBuildMu <- struct{}{}:
		defer func() { <-transportBuildMu }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	hostsMu.Lock()
	if hc, ok := hostConfs[host]; ok && hc.transport != nil {
		hostsMu.Unlock()
		return hc.transport, nil
	}
	doh, insecure := activeDoH, activeInse
	hostsMu.Unlock()

	// 冷启动总预算：解析与 ECH 拉新并行跑；15s 耗尽走缓存/快照兜底
	// （见 coldStartBudget），保证首个请求不被拉新拖死。
	coldCtx, coldCancel := context.WithTimeout(ctx, coldStartBudget)
	defer coldCancel()

	// 并行预拉 ECH 配置：与 A/AAAA 解析同时进行，冷启动串行段从
	// “解析12s + 拉新12s”收敛为“max(解析, 拉新)”。仅 AS13335 主机需要
	// ECH，是否为 AS13335 要等解析结果，故无条件预拉并在非 AS13335 时
	// 丢弃——多一次 HTTPS 查询的代价远小于串行等待。
	type echRes struct {
		b   []byte
		src string
	}
	echCh := make(chan echRes, 1)
	go func() {
		b, src := loadECHConfigWithFallbacksContext(coldCtx, host, doh)
		echCh <- echRes{b, src}
	}()

	hc := &hostConf{}
	if ips, err := resolveViaDoHContext(coldCtx, host, doh); err == nil {
		hc.ips = ips
		hc.as13335 = allCloudflareAS13335(ips)
		setDNSInfo("%s: %d DoH address(es), AS13335=%v", host, len(ips), hc.as13335)
	} else {
		noteLog("DoH resolve for %s failed: %v", host, err)
		// DoH 失败时用种子 TXT 下发的优选 IP 兜底直连（不抛错断网）。
		// 与 Han1meViewer 已验证方案一致：宁可走种子 IP 直连 + ECH，
		// 也不要因为 DoH 被墙/抖动就完全断网。
		mu.Lock()
		fallbackIPs := append([]string(nil), customIPs...)
		mu.Unlock()
		if len(fallbackIPs) > 0 {
			hc.ips = fallbackIPs
			// 种子 IP 一般是 Cloudflare 边缘，按 AS13335 处理以启用 ECH。
			hc.as13335 = allCloudflareAS13335(fallbackIPs)
			setDNSInfo("%s: DoH failed, using %d seed IP(s) fallback, AS13335=%v",
				host, len(fallbackIPs), hc.as13335)
		} else {
			hc.ips = nil
			hc.as13335 = false
			setDNSInfo("%s: DoH failed and no seed IP fallback", host)
		}
	}
	// ECH 配置获取顺序(AS13335 主机):
	//   1. 本地缓存(5h TTL)—— 之前从 cloudflare-ech.com / 目标 ech= / retry 学到的
	//   2. cloudflare-ech.com 的 HTTPS ech= (Cloudflare 官方 ECH 公钥)
	//   3. 目标自身 HTTPS 记录的 ech=
	//   4. operator 下发的 fallback
	// 拿到后立即落盘,后续连接直接读缓存握手。
	var _ech []byte
	if hc.as13335 {
		// 取并行预拉结果；冷启动预算耗尽时预拉 goroutine 可能尚未返回，
		// 立即用落盘缓存/内置快照兜底（loadECHConfigWithFallbacksContext
		// 本身对这两级是纯本地读、不会阻塞），保证首个请求不被拉新拖死。
		select {
		case r := <-echCh:
			_ech = r.b
			hc.setECHSource(r.src)
		case <-coldCtx.Done():
			// 冷启动预算耗尽：只用本地兜底(落盘缓存/operator/内置快照)
			// 立即建 transport，绝不再发起新一轮网络拉新；快照若已轮换
			// 失效，拨号层 forced-refresh 会自愈。
			b2, src2 := localECHFallback(host)
			_ech = b2
			hc.setECHSource(src2)
		}
		hc.setECH(_ech)
		if len(_ech) > 0 {
			setConfigInfo("%d bytes for %s", len(_ech), host)
		} else {
			setConfigInfo("no ECHConfigList for AS13335 host %s", host)
		}
	} else {
		setConfigInfo("%s is not AS13335; ordinary TLS via DoH", host)
	}
	hc.transport = newHostTransport(host, hc, insecure)

	hostsMu.Lock()
	hostConfs[host] = hc
	hostsMu.Unlock()
	noteLog("host %s ready (%d addr(s), ech=%v)", host, len(hc.ips), len(_ech) > 0)
	return hc.transport, nil
}

// hostTransport 按单次连接的 ALPN 协商结果分发请求：协商到 h2 时走
// golang.org/x/net/http2.Transport（自带连接池与多路复用），协商到
// http/1.1（或服务端未协商 ALPN）时走标准 http.Transport 的 HTTP/1.1
// 路径，两者绝不混用。
//
// 为什么不沿用标准库 Transport + ForceAttemptHTTP2（2026-12-31 真机
// malformed HTTP response 根因）：CI 的 Go 1.26.8 在自定义 DialTLSContext
// 分支只对 *tls.Conn 做类型断言来填充 tlsState，uTLS 的 *utls.UConn 必被
// 跳过，tlsState 为 nil → 即使 ALPN 协商到 h2 也按 HTTP/1.1 解析服务端
// 的 HTTP/2 SETTINGS 帧。浏览器指纹的 ALPN 顺序（h2, http/1.1）保持不变，
// 由本分发层按实际协商结果选路，与 Go 版本无关。
type hostTransport struct {
	h1 *http.Transport
	h2 *http2.Transport

	mu          sync.Mutex
	proto       string // 最近一次连接协商到的 ALPN："h2" / "http/1.1" / ""（未协商）
	h1Confirmed bool   // 已确认该 host 走 HTTP/1.1（协商为 http/1.1 或未协商）
}

// errNotH2Negotiated 表示连接已建立但未协商到 h2（协商为 http/1.1 或无 ALPN）。
var errNotH2Negotiated = errors.New("echproxy: connection did not negotiate h2")

// errH2Negotiated 表示在 HTTP/1.1 路径上实际协商到了 h2（连接已关、请求未写出）。
var errH2Negotiated = errors.New("echproxy: connection negotiated h2 on HTTP/1.1 path")

// newHostTransport 为 host 构造分发 transport：h1 与 h2 共用同一条
// hostDialContext 拨号链（ECH/fail-closed/逐 IP 重试逻辑全部保留）。
func newHostTransport(host string, hc *hostConf, insecure bool) *hostTransport {
	ht := &hostTransport{}
	dial := hostDialContext(host, hc, insecure)
	dialTLS := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if nc, ok := c.(*negotiatedConn); ok {
			ht.mu.Lock()
			ht.proto = nc.proto
			if nc.proto == "http/1.1" {
				ht.h1Confirmed = true
			}
			ht.mu.Unlock()
		}
		return c, nil
	}
	// HTTP/1.1 路径：TLSNextProto 空 map 关闭标准库内置 HTTP/2（文档明示的
	// 禁用方式），ForceAttemptHTTP2 保持 false；拨号协商到 h2 时立即关连接
	// 报错，绝不把 h2 连接交给 HTTP/1.1 解析。
	ht.h1 = &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialTLS(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if nc, ok := c.(*negotiatedConn); ok && nc.proto == "h2" {
				c.Close()
				return nil, errH2Negotiated
			}
			return c, nil
		},
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConns:          10,
		MaxIdleConnsPerHost:   4,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	// HTTP/2 路径：拨号后校验协商结果，非 h2 立即关连接并报错，
	// 由 RoundTrip 回退到 h1 路径重发（此时请求尚未写出，body 未消费）。
	ht.h2 = &http2.Transport{
		// x/net/http2.Transport 无连接上限字段（默认不限），
		// 靠多路复用单连接承载并发，连接数本身不是瓶颈。
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			c, err := dialTLS(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if nc, ok := c.(*negotiatedConn); !ok || nc.proto != "h2" {
				c.Close()
				return nil, errNotH2Negotiated
			}
			return c, nil
		},
	}
	return ht
}

func (ht *hostTransport) currentProto() string {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	return ht.proto
}

// RoundTrip 按已记录的协商结果选路；首次请求先探 h2，确认非 h2 后回退
// h1 并记住结论，后续请求不再重复探测。拨号阶段的跨路重试只发生在
// 请求尚未写出时（协商结果在拨号层已校验、连接已关），body 未被消费。
func (ht *hostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ht.mu.Lock()
	proto, h1Confirmed := ht.proto, ht.h1Confirmed
	ht.mu.Unlock()
	if proto == "h2" {
		resp, err := ht.h2.RoundTrip(req)
		if err != nil && ht.currentProto() == "http/1.1" {
			return ht.h1.RoundTrip(req)
		}
		return resp, err
	}
	if proto == "http/1.1" || h1Confirmed {
		resp, err := ht.h1.RoundTrip(req)
		if err != nil && ht.currentProto() == "h2" {
			return ht.h2.RoundTrip(req)
		}
		return resp, err
	}
	resp, err := ht.h2.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if ht.currentProto() != "h2" {
		ht.mu.Lock()
		ht.h1Confirmed = true
		ht.mu.Unlock()
		return ht.h1.RoundTrip(req)
	}
	return nil, err
}

// hostDialContext dials a secondary host over its DoH-resolved addresses.
// AS13335 hosts always use ECH: their own HTTPS ech= is preferred, otherwise
// the operator-published fallback ConfigList is used.
func hostDialContext(host string, hc *hostConf, insecure bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			port = "443"
		}
		mu.Lock()
		custom := append([]string(nil), customIPs...)
		mu.Unlock()
		// Prefer the addresses published for this host. A manually curated
		// Cloudflare edge can be useful as a fallback, but it is not guaranteed
		// to serve every Cloudflare customer or application endpoint reliably.
		cands := make([]string, 0, len(custom)+len(hc.ips))
		for _, ip := range hc.ips {
			cands = append(cands, net.JoinHostPort(ip, port))
		}
		if hc.as13335 {
			for _, ip := range custom {
				cands = append(cands, net.JoinHostPort(ip, port))
			}
		}
		// Edge Restricted 冷却过滤：被 CF 逐 IP 拒绝的地址本会话内跳过
		// （全部候选冷却时 filterBlocked 自动放行最早到期的一个）。
		cands = hc.filterBlocked(cands)

		if len(cands) == 0 {
			return nil, fmt.Errorf("no clean DoH-resolved addresses for %s; fail-closed, no system DNS", host)
		}
		d := &net.Dialer{Timeout: dialTimeout}
		var raw net.Conn
		dialedIP := ""
		// 并发尝试所有候选 IP（happy-eyeballs 风格，取第一个成功者）：
		// 2026-08-15 —— 移动宽带下部分 CF 优选 IP 不可达（connect 超时），
		// 串行逐个试 = 每个 5s+，最坏全试完才轮到可用 IP。并发让最快可达
		// 的 IP 直接胜出，失败候选的连接随即关闭，总耗时 ≈ 最优 IP RTT。
		if len(cands) == 1 {
			raw, err = d.DialContext(ctx, "tcp", cands[0])
			dialedIP = cands[0]
		} else {
			type dialRes struct {
				c  net.Conn
				e  error
				ip string
			}
			dctx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel()
			ch := make(chan dialRes, len(cands))
			for _, c := range cands {
				cc := c
				go func() {
					conn, derr := d.DialContext(dctx, "tcp", cc)
					ch <- dialRes{conn, derr, cc}
				}()
			}
			var firstErr error
			for range cands {
				r := <-ch
				switch {
				case r.e == nil && raw == nil:
					raw = r.c // 第一个成功者胜出
					dialedIP = r.ip
					cancel()
				case r.c != nil:
					r.c.Close() // 未选中的成功连接立即关闭
				case firstErr == nil:
					firstErr = r.e
				}
			}
			if raw == nil {
				err = firstErr
			}
		}
		if raw == nil {
			// 2026-08-15 失败重扫（用户方案："如果出现连接失败，重复这个模块"）：
			// 所有候选 dial 失败 = 优选 IP 失效（网络切换/IP 被墙）→
			// 清缓存 + 后台重跑三阶段优选，新 IP 前置到 customIPs。
			go func() {
				cachePathMu.RLock()
				cp := cachePath
				cachePathMu.RUnlock()
				hostsMu.Lock()
				dohNow := activeDoH
				hostsMu.Unlock()
				clearIPCache(cp)
				ips := optimizeFastIPs(cp, dohNow)
				if len(ips) > 0 {
					mu.Lock()
					seen := make(map[string]bool, len(customIPs)+len(ips))
					var fresh []string
					// 官方解析 IP（远程配置）优先，优选 IP 殿后兜底
					for _, ip := range customIPs {
						if !seen[ip] {
							seen[ip] = true
							fresh = append(fresh, ip)
						}
					}
					for _, ip := range ips {
						if !seen[ip] && isCloudflareAS13335(ip) {
							seen[ip] = true
							fresh = append(fresh, ip)
						}
					}
					customIPs = fresh
					mu.Unlock()
					noteLog("re-scan after dial failure seed=wto.org: %v", ips)
				} else {
					noteLog("re-scan after dial failure: no reachable IP")
				}
			}()
			return nil, fmt.Errorf("dial %s failed: %w", host, err)
		}

		// uTLS Chrome ClientHello（见 browser.go）：cipher/扩展顺序、
		// supported_groups、key shares、GREASE、ECH 扩展与真 Chrome 对齐。
		// 2026-12-31 修复（真机日志 "plain TLS handshake failed"）：
		// 主域名此前与次级上游共用本函数，ECH 失败后三处降级普通 TLS，
		// 且只试第一个连通 IP、失败不换 IP、不刷新配置。改为：
		//   - 受保护域（isProtectedHost）：ECH 失败绝不降级普通 TLS；
		//     依次换候选 IP 逐个试 ECH 握手，含 server retry_configs 兜底；
		//     全部失败后强制刷新 ECH 配置（绕缓存）再逐 IP 重试一轮，
		//     仍失败则 fail-closed 返回错误，绝不暴露明文 SNI。
		//   - 非 AS13335 次级上游：普通 TLS（无 ECH 可言）。
		//   - AS13335 非受保护上游：ECH 失败保留降级普通 TLS 兜底连通性。
		protected := isProtectedHost(host)
		echAttempt := func(candidate string, echList []byte) (net.Conn, error, *utls.ECHRejectionError) {
			r, derr := d.DialContext(ctx, "tcp", candidate)
			if derr != nil {
				return nil, derr, nil
			}
			cfg := newChromeTLSConfig(host, echList, insecure, nil)
			hctx, cancel := context.WithTimeout(ctx, dialTimeout)
			tc := browserTLSClient(r, cfg)
			herr := tc.HandshakeContext(hctx)
			cancel()
			if herr != nil {
				r.Close()
				var rej *utls.ECHRejectionError
				if errors.As(herr, &rej) {
					return nil, herr, rej
				}
				return nil, herr, nil
			}
			if len(echList) > 0 && !tc.ConnectionState().ECHAccepted {
				r.Close()
				return nil, errors.New("ECH not accepted by server"), nil
			}
			return wrapNegotiated(tc), nil, nil
		}
		if !hc.as13335 {
			// 非 Cloudflare 上游：无 ECH，普通 TLS over DoH 地址。
			if conn, herr, _ := echAttempt(dialedIP, nil); herr == nil {
				hc.setLastDialedIP(dialedIP)
				return conn, nil
			} else {
				noteLog("plain TLS via %s failed for non-ECH host %s: %v", dialedIP, host, herr)
				return plainTLSHandshake(ctx, host, d, cands, insecure, false)
			}
		}
		// AS13335：ECH 主路径。当前配置为空（未拉到）时受保护域先强制刷新一次。
		echList := hc.getECH()
		echSource := hc.getECHSource()
		if len(echList) == 0 && protected {
			noteLog("protected host %s has no ECH config; forcing refresh before handshake", host)
			if b, src := refreshECHConfigContext(ctx, host); len(b) > 0 {
				echList = b
				echSource = src
				hc.setECH(b)
				hc.setECHSource(src)
				setConfigInfo("%d bytes for %s, source: %s", len(b), host, src)
			}
		}
		raw.Close() // 并发优选胜出的裸连接作废，下方按候选顺序逐个 ECH 拨号（与原 retry 路径一致）
		ordered := cands
		if dialedIP != "" {
			ordered = append([]string{dialedIP}, cands...)
		}
		tryRound := func(list []byte, source string, stopOnTimeout bool) (net.Conn, error, bool) {
			var lastErr error
			for _, cand := range ordered {
				conn, herr, rej := echAttempt(cand, list)
				if herr == nil {
					if len(list) > 0 {
						hc.setECH(list)
					}
					cachePathMu.RLock()
					cp := cachePath
					cachePathMu.RUnlock()
					if shouldPersistECHSource(source) {
						storePublicECHCache(cp, host, list)
					}
					setShakeInfo("ok via %s ECHAccepted=true dial=%s", orNone(configInfo), cand)
					hc.setLastDialedIP(cand)
					return conn, nil, false
				}
				lastErr = herr
				noteLog("ECH handshake via %s failed for %s: %v", cand, host, herr)
				if stopOnTimeout && isTimeoutError(herr) {
					return nil, herr, true
				}
				// 服务器给了 retry_configs：用新公钥在同一候选上兜底一次并缓存。
				if rej != nil && len(rej.RetryConfigList) > 0 {
					if conn2, herr2, _ := echAttempt(cand, rej.RetryConfigList); herr2 == nil {
						hc.setECH(rej.RetryConfigList)
						hc.setECHSource("server retry_configs")
						cachePathMu.RLock()
						cp := cachePath
						cachePathMu.RUnlock()
						storePublicECHCache(cp, host, rej.RetryConfigList)
						setConfigInfo("%d bytes for %s, source: server retry_configs (cached)", len(rej.RetryConfigList), host)
						setShakeInfo("ok via %s ECHAccepted=true source=server retry_configs dial=%s", cand, cand)
						hc.setLastDialedIP(cand)
						return conn2, nil, false
					} else {
						lastErr = herr2
						noteLog("ECH retry_configs handshake via %s failed for %s: %v", cand, host, herr2)
						if stopOnTimeout && isTimeoutError(herr2) {
							return nil, herr2, true
						}
					}
				}
			}
			return nil, lastErr, false
		}
		if conn, herr, timedOut := tryRound(echList, echSource, true); herr == nil {
			return conn, nil
		} else if protected {
			if timedOut {
				noteLog("ECH timeout for %s; refreshing before trying another candidate", host)
			}
			// 受保护域：强制刷新 ECH 配置（绕缓存：DoH 多端点 → 内置快照）后
			// 逐 IP 再试一轮；仍失败 fail-closed，绝不降级普通 TLS。
			setShakeInfo("ECH failed for protected host %s (%v); forcing ECH config refresh and retrying all candidates", host, herr)
			noteLog("protected host %s ECH round failed: %v; refreshing ECH config", host, herr)
			fresh, src := refreshECHConfigContext(ctx, host)
			if len(fresh) > 0 {
				hc.setECH(fresh)
				hc.setECHSource(src)
				setConfigInfo("%d bytes for %s, source: %s", len(fresh), host, src)
				if conn2, herr2, _ := tryRound(fresh, src, false); herr2 == nil {
					return conn2, nil
				} else {
					setShakeInfo("FAILED protected host %s after ECH refresh (source=%s): %v; refusing plain TLS fallback", host, src, herr2)
					return nil, fmt.Errorf("ECH handshake failed for protected host %s after config refresh (source=%s): %w (plain TLS fallback DISABLED)", host, src, herr2)
				}
			}
			setShakeInfo("FAILED protected host %s: no ECH config after refresh: %v; refusing plain TLS fallback", host, herr)
			return nil, fmt.Errorf("ECH handshake failed for protected host %s and no ECH config available after refresh: %w (plain TLS fallback DISABLED)", host, herr)
		} else {
			// AS13335 非受保护上游：保留降级普通 TLS 兜底连通性（原行为）。
			setShakeInfo("ECH handshake failed for %s; downgrading to plain TLS: %v", host, herr)
			return plainTLSHandshake(ctx, host, d, cands, insecure, true)
		}
	}
}

// plainTLSHandshake dials each candidate and performs an ordinary TLS handshake
// (no ECH). Used as the last-resort fallback so a broken/rotated ECH config
// can never fully block access; the connection still goes through DoH-resolved
// addresses, so the poisoned system resolver is bypassed.
func plainTLSHandshake(ctx context.Context, host string, d *net.Dialer, cands []string, insecure bool, wasECH bool) (net.Conn, error) {
	var lastErr error
	for _, c := range cands {
		raw, err := d.DialContext(ctx, "tcp", c)
		if err != nil {
			lastErr = err
			continue
		}
		cfg := newChromeTLSConfig(host, nil, insecure, nil)
		tctx, cancel := context.WithTimeout(ctx, dialTimeout)
		tc := browserTLSClient(raw, cfg)
		err = tc.HandshakeContext(tctx)
		cancel()
		if err != nil {
			raw.Close()
			lastErr = err
			continue
		}
		if wasECH {
			setShakeInfo("ok via %s plain TLS (ECH downgraded)", c)
		}
		if hc, ok := hostConfFor(host); ok {
			hc.setLastDialedIP(c)
		}
		return wrapNegotiated(tc), nil
	}
	if lastErr == nil {
		lastErr = errors.New("no dial candidates")
	}
	return nil, fmt.Errorf("plain TLS handshake failed: %w", lastErr)
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	em := strings.ToLower(err.Error())
	return strings.Contains(em, "timeout") || strings.Contains(em, "deadline exceeded")
}

// --- ECH transport --------------------------------------------------------

func newECHTransport(sni string, echList []byte, cachePath string, insecure bool) *http.Transport {
	return &http.Transport{
		DialTLSContext:        echDialContext(sni, echList, cachePath, insecure),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// parseIPList splits a comma/space separated list into valid IP literals.
func parseIPList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '	' || r == ';'
	}) {
		f = strings.TrimSpace(f)
		if net.ParseIP(f) != nil {
			out = append(out, f)
		}
	}
	return out
}

// domesticDoHHosts 是国内公共 DoH（阿里/腾讯/360/OneDNS 等）。
// 2027-01-02 用户定：被污染域名禁用国内 DoH 解析，只走干净种子/Gateway，
// 失败 fail-closed。用户自填/远程配置下发的国内端点一律跳过不用。
var domesticDoHHosts = map[string]bool{
	"dns.alidns.com": true, "doh.pub": true, "dns.pub": true,
	"doh.360.cn": true, "dns.360.cn": true,
	"doh.onedns.net": true, "dns.onedns.net": true,
	"223.5.5.5": true, "223.6.6.6": true,
	"119.29.29.29": true, "119.28.28.28": true,
	"180.76.76.76": true, "114.114.114.114": true,
}

func isDomesticDoHEndpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	return domesticDoHHosts[strings.ToLower(u.Hostname())]
}

// cleanDoHSeedIPs 是已知干净 DoH 端点域名的种子 IP（直连+SNI，不经任何
// DNS 解析）。Gateway 端点用内置快照；其余只认官方 anycast 种子。
// 未知端点域名没有干净种子 → 返回 nil，上层 fail-closed，绝不拿系统
// DNS 解析端点域名（端点域名本身就可能被污染）。
func cleanDoHSeedIPs(host string) []string {
	h := strings.ToLower(host)
	switch {
	case net.ParseIP(h) != nil:
		return []string{h}
	case strings.HasSuffix(h, ".cloudflare-gateway.com") || h == "cloudflare-gateway.com":
		return append([]string(nil), builtinDoHHostIPs...)
	case h == "cloudflare-dns.com":
		return []string{"1.1.1.1", "1.0.0.1"}
	case h == "dns.google":
		return []string{"8.8.8.8", "8.8.4.4"}
	case h == "dns.quad9.net":
		return []string{"9.9.9.9", "149.112.112.112"}
	}
	return nil
}

// resolveDoHHostIPs 返回 DoH 端点域名的干净种子 IP 列表，用于直连端点
// （SNI/Host 仍是端点域名）。不查系统 DNS、不查国内 DoH：端点域名本身
// 可能被污染，系统解析结果不可信（旧逻辑系统 DNS 优先+快照兜底，已撤）。
// doh 参数可能是逗号分隔的多个端点，取第一个有干净种子的即可；
// 国内端点直接跳过。都没有种子时返回 nil，上层 fail-closed。
func resolveDoHHostIPs(doh string) []string {
	for _, part := range strings.Split(doh, ",") {
		part = strings.TrimSpace(part)
		if part == "" || isDomesticDoHEndpoint(part) {
			continue
		}
		u, err := url.Parse(part)
		if err != nil || u.Hostname() == "" {
			continue
		}
		if ips := cleanDoHSeedIPs(u.Hostname()); len(ips) > 0 {
			return ips
		}
	}
	return nil
}

// dialCandidates returns the addresses to try, in order:
// user-supplied IPs, then DoH-resolved (IPv4 first). No system-DNS
// last resort: the target host is poisoned, fail closed instead
// (2027-01-02 用户定).
func dialCandidates(addr string) []string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "443"
	}
	mu.Lock()
	custom := append([]string(nil), customIPs...)
	ips := append([]string(nil), upstreamIPs...)
	mu.Unlock()

	out := make([]string, 0, len(custom)+len(ips))
	for _, ip := range custom {
		out = append(out, net.JoinHostPort(ip, port))
	}
	for _, ip := range ips {
		out = append(out, net.JoinHostPort(ip, port))
	}
	return out
}

// echDialContext dials the upstream and performs a TLS 1.3 handshake with ECH.
func echDialContext(sni string, echList []byte, cachePath string, insecure bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var logged sync.Once
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := &net.Dialer{Timeout: dialTimeout}
		candidates := dialCandidates(addr)
		var lastErr error

		// An edge can reset or reject an otherwise valid ECH connection. Try every
		// configured edge before failing, but never downgrade this protected path to
		// ordinary TLS (which would expose the real AO3 SNI).
		for _, dialed := range candidates {
			raw, err := d.DialContext(ctx, "tcp", dialed)
			if err != nil {
				lastErr = err
				noteLog("dial %s failed: %v", dialed, err)
				continue
			}

			// Chrome ClientHello + ECH（ECH 要求 TLS1.3，newChromeTLSConfig
			// 在 echList 非空时自动抬到 TLS13）。
			cfg := newChromeTLSConfig(sni, echList, insecure, nil)
			hctx, cancel := context.WithTimeout(ctx, dialTimeout)
			tc := browserTLSClient(raw, cfg)
			err = tc.HandshakeContext(hctx)
			cancel()

			// Do not use server retry_configs. This proxy validates the ECH
			// configuration obtained for the target host itself, without silently
			// switching to a server-provided configuration.
			var rej *utls.ECHRejectionError
			if errors.As(err, &rej) && len(rej.RetryConfigList) > 0 {
				setStatus("ECH rejected via %s; server retry_configs ignored", dialed)
			}
			if err != nil {
				raw.Close()
				lastErr = err
				noteLog("ECH handshake via %s failed; trying next candidate: %v", dialed, err)
				continue
			}
			st := tc.ConnectionState()
			logged.Do(func() {
				setShakeInfo("ok via %s ECHAccepted=%v TLS=%s ALPN=%q",
					dialed, st.ECHAccepted, tlsVersionName(st.Version), st.NegotiatedProtocol)
			})
			return wrapNegotiated(tc), nil
		}
		// 所有 ECH 候选都失败 → 直接报错，绝不降级到普通 TLS。
		// 降级会暴露真实 SNI (archiveofourown.org)，导致 Cloudflare 返回
		// Challenge 页面；WebView 无法在挑战窗口外完成验证，登录会陷入
		// 无限循环。宁可请求失败，也不降级暴露 SNI。
		setShakeInfo("FAILED after %d ECH candidate(s): %v; refusing plain TLS fallback to avoid Cloudflare challenge", len(candidates), lastErr)
		return nil, fmt.Errorf("all %d ECH candidates failed for %s; last error: %w (plain TLS fallback DISABLED to prevent Cloudflare challenge)", len(candidates), sni, lastErr)
	}
}

// --- DoH ------------------------------------------------------------------

type dohResp struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// dohDialContext returns a DialContext that connects to the DoH endpoint via
// the user-supplied preferred IPs (SNI/domain stays the endpoint's hostname).
// Rationale: the DoH endpoint domain (e.g. cloudflare-gateway.com) can itself
// be DNS-poisoned / IP-blocked in some regions. Without this, dohQuery would
// fail before it ever gets to query cloudflare-ech.com's HTTPS ech= record,
// so the public ECH config could never be fetched or cached. The DoH endpoint
// is a Cloudflare domain, so the same preferred CF edge IPs apply.
// Returns nil when no preferred IPs are configured (use system DNS).
// dohHostIPCache 缓存 DoH 端点干净种子 IP。
// dohDialContext 被 dohQueryContext 每端点每次调用，旧逻辑每次都重新
// net.LookupHost（最坏 3s）并重复合并内置快照——冷启动拉新路径上这是
// 每路查询都要付的固定税（2027-01-01 292 复盘）。解析一次缓存 5 分钟，
// 系统 DNS 抖动时仍有内置快照兜底，不影响可用性。
var (
	dohHostIPMu    sync.Mutex
	dohHostIPCache []string
	dohHostIPAt    time.Time
)

const dohHostIPCacheTTL = 5 * time.Minute

func dohHostIPsCached(doh string) []string {
	dohHostIPMu.Lock()
	defer dohHostIPMu.Unlock()
	if len(dohHostIPCache) > 0 && time.Since(dohHostIPAt) < dohHostIPCacheTTL {
		return append([]string(nil), dohHostIPCache...)
	}
	ips := resolveDoHHostIPs(doh)
	if len(ips) > 0 {
		dohHostIPCache = append([]string(nil), ips...)
		dohHostIPAt = time.Now()
	}
	return ips
}

func dohDialContext() func(ctx context.Context, network, addr string) (net.Conn, error) {
	mu.Lock()
	custom := append([]string(nil), customIPs...)
	mu.Unlock()
	// 2026-12-31 修复（第三批包真机 DoH 全灭）：无 customIPs 时旧逻辑返回
	// nil 直接走系统 DNS，而电信网络下网关端点域名（pieqllv9i7.*.com）
	// 系统解析正是被污染/超时卡死的那一环；resolveDoHHostIPs 已写好
	// （内置种子兜底）却全仓无人调用。
	// 现在从 activeDoH 解析端点 IP 作为直连候选（SNI 仍是端点域名），
	// customIPs（目标域官方段）排在最前、端点 IP 殿后——注意 Gateway 段
	// IP 只能用来连 DoH 端点本身，绝不能并入连 AO3 的 customIPs（CF 1034）。
	if len(custom) == 0 {
		hostsMu.Lock()
		doh := activeDoH
		hostsMu.Unlock()
		custom = dohHostIPsCached(doh)
	}
	// 无干净种子时也返回拨号器（不返回 nil 走系统 DNS）：只允许 IP 字面量
	// 端点，其余 fail-closed。种子 IP 全部失败同样 fail-closed，绝不回退
	// 系统解析端点域名（2027-01-02 用户定）。
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			port = "443"
		}
		d := &net.Dialer{Timeout: dohTimeout}
		if len(custom) == 0 {
			if net.ParseIP(host) != nil {
				return d.DialContext(ctx, network, addr)
			}
			return nil, errors.New("no clean seed IP for DoH endpoint host; refusing system DNS (fail-closed)")
		}
		var lastErr error
		for _, ip := range custom {
			conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		setDNSInfo("DoH seed IPs all failed (%v); fail-closed, no system DNS fallback", lastErr)
		return nil, lastErr
	}
}

// dohQuery performs a DoH JSON query and returns the answer records.
func dohQuery(endpoint, name, qtype string) (*dohResp, error) {
	return dohQueryContext(context.Background(), endpoint, name, qtype)
}

// dohQueryContext keeps forced ECH refreshes inside the caller's request
// budget. A refresh must never outlive the upstream request that triggered it.
func dohQueryContext(ctx context.Context, endpoint, name, qtype string) (*dohResp, error) {
	// 整体预算：所有端点顺序尝试总超时封顶 dohQueryBudget（12s），
	// 单端点尝试封顶 dohTimeout（5s）。旧逻辑总预算=5s，首个端点慢即可
	// 吃光预算导致后续网关端点误判死（2026-12-31 真机 DoH failed 根因）。
	deadline := time.Now().Add(dohQueryBudget)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	var lastErr error
	for _, base := range strings.Split(endpoint, ",") {
		base = strings.TrimSpace(base)
		if base == "" {
			continue
		}
		if isDomesticDoHEndpoint(base) {
			// 国内 DoH 不得解析被污染域名（2027-01-02 用户定），跳过该端点。
			lastErr = errors.New("domestic DoH endpoint refused for protected domains")
			continue
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("DoH query budget exceeded")
			}
			break
		}
		q := base
		if strings.Contains(q, "?") {
			q += "&"
		} else {
			q += "?"
		}
		q += "name=" + url.QueryEscape(name) + "&type=" + qtype
		req, err := http.NewRequest("GET", q, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("accept", "application/dns-json")
		transport := &http.Transport{}
		if pool := loadAndroidCertPool(); pool != nil {
			transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
		// 用优选 IP 直连 DoH 端点(SNI 保持端点域名),绕开 DoH 端点域名被
		// 污染/封 IP 的问题;未配置优选 IP 时走系统 DNS(原行为)。
		if dc := dohDialContext(); dc != nil {
			transport.DialContext = dc
		}
		remain := time.Until(deadline)
		if remain > dohTimeout {
			remain = dohTimeout
		}
		if remain <= 0 {
			break
		}
		resp, err := (&http.Client{Timeout: remain, Transport: transport}).Do(req.WithContext(ctx))
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("DoH HTTP %d via %s", resp.StatusCode, base)
			resp.Body.Close()
			continue
		}
		var dr dohResp
		err = json.NewDecoder(resp.Body).Decode(&dr)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if dr.Status != 0 {
			lastErr = fmt.Errorf("DoH DNS status %d via %s", dr.Status, base)
			continue
		}
		noteLog("doh.query.ok via %s name=%s type=%s answers=%d", base, name, qtype, len(dr.Answer))
		return &dr, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no DoH endpoint configured")
	}
	noteLog("doh.query.failed name=%s type=%s err=%v", name, qtype, lastErr)
	return nil, lastErr
}

// resolveViaDoH returns the upstream IPs (IPv4 first) for host, using DoH so the
// poisoned system resolver is bypassed entirely.
func resolveViaDoH(host, endpoint string) ([]string, error) {
	return resolveViaDoHContext(context.Background(), host, endpoint)
}

func resolveViaDoHContext(ctx context.Context, host, endpoint string) ([]string, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("no DoH endpoint configured")
	}

	// A 和 AAAA 并行查询，缩短首次请求延迟。
	type result struct {
		ips []string
		err error
	}
	ch4 := make(chan result, 1)
	ch6 := make(chan result, 1)

	go func() {
		var ips []string
		if dr, err := dohQueryContext(ctx, endpoint, host, "A"); err == nil {
			for _, a := range dr.Answer {
				if a.Type == 1 && net.ParseIP(a.Data) != nil {
					ips = append(ips, a.Data)
				}
			}
			ch4 <- result{ips: ips}
		} else {
			ch4 <- result{err: err}
		}
	}()
	go func() {
		var ips []string
		if dr, err := dohQueryContext(ctx, endpoint, host, "AAAA"); err == nil {
			for _, a := range dr.Answer {
				if a.Type == 28 && net.ParseIP(a.Data) != nil {
					ips = append(ips, a.Data)
				}
			}
			ch6 <- result{ips: ips}
		} else {
			ch6 <- result{err: err}
		}
	}()

	var r4, r6 result
	select {
	case r4 = <-ch4:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case r6 = <-ch6:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	out := append(r4.ips, r6.ips...) // IPv4 first — broken/poisoned IPv6 is common
	if len(out) == 0 {
		if r4.err != nil {
			return nil, r4.err
		}
		return nil, errors.New("no A/AAAA records returned")
	}
	return out, nil
}

// quotedRe extracts the quoted chunks of a TXT record. Long TXT values are
// split into multiple 255-byte strings, which DoH returns as "a" "b".
var quotedRe = regexp.MustCompile(`"([^"]*)"`)

// FetchTxt looks up the TXT records of `name` over DoH and returns them, one
// record per line, with quoting removed and split chunks re-joined.
//
// Used for remote configuration: the operator publishes a TXT record such as
//
//	v=co3ech1; doh=https://example.com/dns-query; ip=104.20.8.2,104.20.9.2
//
// so end users can pull working settings without knowing what DoH even is.
// The lookup itself goes over DoH, so a poisoned system resolver can't spoof it.
func FetchTxt(doh, name string) (string, error) {
	if strings.TrimSpace(doh) == "" {
		return "", errors.New("no DoH endpoint configured")
	}
	if strings.TrimSpace(name) == "" {
		return "", errors.New("no config domain given")
	}
	dr, err := dohQuery(doh, name, "TXT")
	if err != nil {
		return "", err
	}
	var lines []string
	for _, a := range dr.Answer {
		if a.Type != 16 { // TXT
			continue
		}
		s := a.Data
		if m := quotedRe.FindAllStringSubmatch(s, -1); len(m) > 0 {
			var b strings.Builder
			for _, g := range m {
				b.WriteString(g[1])
			}
			s = b.String()
		}
		s = strings.TrimSpace(s)
		if s != "" {
			lines = append(lines, s)
		}
	}
	if len(lines) == 0 {
		return "", errors.New("no TXT records found for " + name)
	}
	return strings.Join(lines, "\n"), nil
}

var echParamRe = regexp.MustCompile(`(?:^|\s)ech="?([A-Za-z0-9+/=]+)"?`)

// fetchECHViaDoH queries HTTPS (type 65) and accepts both textual SVCB output
// and RFC 3597 wire-format output returned by different DoH providers.
func fetchECHViaDoH(host, endpoint string) ([]byte, error) {
	return fetchECHViaDoHContext(context.Background(), host, endpoint)
}

func fetchECHViaDoHContext(ctx context.Context, host, endpoint string) ([]byte, error) {
	dr, err := dohQueryContext(ctx, endpoint, host, "HTTPS")
	if err != nil {
		return nil, err
	}
	for _, a := range dr.Answer {
		if a.Type != 65 {
			continue
		}
		if match := echParamRe.FindStringSubmatch(a.Data); match != nil {
			value, err := base64.StdEncoding.DecodeString(match[1])
			if err != nil {
				return nil, fmt.Errorf("ECH base64: %w", err)
			}
			return value, nil
		}
		if value, err := parseSVCBWireECH(a.Data); err == nil {
			return value, nil
		}
	}
	return nil, errors.New("no ech= parameter in HTTPS record")
}

// parseSVCBWireECH extracts SvcParam key 5 (ech) from RFC 3597 form:
// "\\# <wire-length> <hex bytes>".
func parseSVCBWireECH(data string) ([]byte, error) {
	if !strings.HasPrefix(data, `\# `) {
		return nil, errors.New("not RFC3597 wire format")
	}
	parts := strings.Fields(data)
	if len(parts) < 3 {
		return nil, errors.New("malformed RFC3597 wire format")
	}
	hexBytes := strings.Join(parts[2:], "")
	wire, err := hex.DecodeString(hexBytes)
	if err != nil || len(wire) < 3 {
		return nil, errors.New("invalid SVCB wire data")
	}
	position := 2 // priority
	for position < len(wire) && wire[position] != 0 {
		length := int(wire[position])
		position += 1 + length
		if position > len(wire) {
			return nil, errors.New("invalid SVCB target")
		}
	}
	position++
	for position+4 <= len(wire) {
		key := int(wire[position])<<8 | int(wire[position+1])
		length := int(wire[position+2])<<8 | int(wire[position+3])
		position += 4
		if position+length > len(wire) {
			return nil, errors.New("invalid SVCB parameter")
		}
		if key == 5 {
			return append([]byte(nil), wire[position:position+length]...), nil
		}
		position += length
	}
	return nil, errors.New("no ECH SvcParam")
}

type publicECHCache struct {
	Host      string `json:"host"`
	ConfigB64 string `json:"config_b64"`
	ExpiresAt int64  `json:"expires_at"`
}

// The cache is deliberately limited to a public ECHConfigList and expiry.
// It is shared by all proxy starts in this app installation; it never stores
// HTTP data, cookies, credentials, private keys, or a bypass decision.
func loadPublicECHCache(path, host string) ([]byte, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var record publicECHCache
	if json.Unmarshal(data, &record) != nil || !strings.EqualFold(record.Host, host) || record.ExpiresAt <= time.Now().Unix() {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(record.ConfigB64)
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}

func storePublicECHCache(path, host string, config []byte) {
	if strings.TrimSpace(path) == "" || len(config) == 0 {
		return
	}
	record, err := json.Marshal(publicECHCache{Host: strings.ToLower(host), ConfigB64: base64.StdEncoding.EncodeToString(config), ExpiresAt: time.Now().Add(publicECHCacheTTL).Unix()})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".echconfig-")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(record); err != nil {
		tmp.Close()
		return
	}
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return
	}
	if err = tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(name, path)
}

// shouldPersistECHSource follows the source selected by the application. Static
// operator/built-in fallbacks are one-shot values and must never be inferred by
// comparing bytes (a live key may legitimately equal an old snapshot).
func shouldPersistECHSource(source string) bool {
	// 静态兜底来源名里也含 "forced refresh"（如 "operator fallback (forced
	// refresh)"），必须先排除，否则会把一次性兜底值误落盘。
	if strings.Contains(source, "operator fallback") ||
		strings.Contains(source, "built-in") ||
		strings.Contains(source, "disk cache") {
		return false
	}
	return strings.Contains(source, "live fetch") ||
		strings.Contains(source, "forced refresh") ||
		strings.Contains(source, "server retry_configs")
}

// cloudflareECHHost 是 Cloudflare 官方的 ECH 公钥发布点。它的 HTTPS 记录里
// 带 ech= 参数,代表 Cloudflare 边缘的当前 ECH 公钥,适用于所有 Cloudflare
// 托管的 AS13335 目标(archiveofourown.org 即其中之一)。
const cloudflareECHHost = "cloudflare-ech.com"

// builtinCFECHConfigB64 是 cloudflare-ech.com 当前 HTTPS 记录的 ech= 参数快照,
// 内置为最后兜底:部分区域(如福建)封禁 cloudflare-ech.com 的 IP 或干扰 DoH,
// 导致公共 ECH 公钥拉不到、缓存填充不了。内置后即使 DoH 全挂,AS13335 主机
// 仍能用这份公钥发起 ECH 握手;公钥轮换由服务器 retry_configs 兜底(握手被拒
// 时自动用新公钥重试),内置值过期无害。2026-08-13 抓取自 cloudflare-ech.com。
// 2026-12-31 更新:旧快照(AEX+DQBBNAAgACCyup0...)已轮换失效——沙箱实测
// 旧公钥握手报证书校验失败(服务端回落到 cloudflare-ech.com 证书),
// 新公钥 ECHAccepted=true。当前值经 cloudflare-dns.com / one.one.one.one /
// dns.google / pieqllv9i7.cloudflare-gateway.com 四端点交叉核对一致
// (archiveofourown.org 与 cloudflare-ech.com 同值)。注意:沙箱在境外,
// 电信网络可达性仍需真机复测。
// 2026-12-31 晚间值(AEX+DQBBCAAgACDi...)在 2027-01-01 真机已证实轮换
// 失效(握手回落 cloudflare-ech.com 默认证书被拒,见稳定性包诊断)。
// 2027-01-01 沙箱交叉核对(03:34Z):cloudflare-dns.com、one.one.one.one、
// dns.google/resolve、pieqllv9i7/m2b4x7vw98/dz1598pphb 三个网关端点,
// 对 cloudflare-ech.com 与 archiveofourown.org 两个主机名给出的
// HTTPS ech= 全部一致为下值(无并行双值),解码 71 字节。沙箱出网有
// 透明代理,此值仅作 DoH 全挂时的最后兜底,实时拉取成功为准。
// 2027-01-01 晚间(约 10:00Z)再次轮换:03:34Z 值在晚间已失效(真机诊断:
// 握手回落 cloudflare-ech.com 默认证书被拒)。10:00Z 沙箱复核:cloudflare-dns.com、
// one.one.one.one、dns.google/resolve、pieqllv9i7/m2b4x7vw98/dz1598pphb 六端点
// 对两个主机名给出的 ech= 全部一致为下值(TTL 46-300s,无并行双值),解码 71 字节。
// ECH 公钥轮换频繁(当天多次),此快照仅作 DoH 全挂时的最后兜底;正常路径必须
// 靠实时拉取(retry_configs/内置默认 DoH)自愈,绝不能依赖快照长期可用。
// 2027-01-01 23:40Z(292 复盘轮)再次轮换：六端点交叉核对一致为下值
// (TTL 82-300s，无并行双值)，71 字节；292 内置值
// AEX+DQBBAQAgACCDj0xj... 已失效。快照仍只作 DoH 全挂兜底。
const builtinCFECHConfigB64 = "AEX+DQBBNgAgACDxwiY3rIgLHE5qjRHYE9Rs3Zv6XHE3i3BybvqbVRqJSQAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA="

// builtinDoHHostIPs 是 Cloudflare Gateway DoH 端点域名当前解析的 IP 快照
// (2026-08-13 实测 pieqllv9i7.cloudflare-gateway.com → 162.159.36.5/20)。
// 属于 AS13335;部分区域(福建)封禁目标站点 CF 边缘 IP 时 DoH 端点 IP 仍可达。
// 作为 DoH 端点 IP 自动并入 ECH 候选的兜底(系统 DNS 被污染时仍能用)。
var builtinDoHHostIPs = []string{"162.159.36.5", "162.159.36.20"}

// defaultDoH 是 Go 代理自带的默认 DoH 端点(逗号分隔,顺序即优先级)。
// 历史上 DoH 端点只能由 JS 启动参数传入,而安卓业务流量走 OkHttp 工厂直连
// 本地代理、echKy.js 仅在打开调试/导出页时才被加载,日常使用中 JS 带参启动
// 根本不发生 → Go 侧 activeDoH 恒为空 → 实时拉取 ECH 配置永远失败、只能用
// 已轮换失效的内置快照(2027-01-01 晚间真机诊断实锤)。原生启动链改在
// EchProxyCore 内置同样的默认端点兜底;此处再加一层:Start 收到空 doh 时
// 用本常量,保证任何入口空参启动的实例也具备拉新能力。JS 显式传入的端点
// 优先(见 Start 内 effDoh 合并),用户在设置页的自定义值仍生效。
const defaultDoH = "https://pieqllv9i7.cloudflare-gateway.com/dns-query,https://m2b4x7vw98.cloudflare-gateway.com/dns-query,https://dz1598pphb.cloudflare-gateway.com/dns-query"

// loadECHConfigWithFallbacks returns the ECHConfigList for an AS13335 host,
// trying in order:
//  1. the local 5h disk cache (learned from a previous fetch or retry_configs)
//  2. cloudflare-ech.com's HTTPS ech= (Cloudflare's official ECH public key)
//  3. the target's own HTTPS ech= record
//  4. the operator-published fallback ECHConfigList
//
// The first successful source is persisted to the cache so subsequent
// connections handshake straight from cache without another DoH round-trip.
func loadECHConfigWithFallbacks(host, doh string) ([]byte, string) {
	return loadECHConfigWithFallbacksContext(context.Background(), host, doh)
}

// localECHFallback 只读本地兜底（落盘缓存 → operator fallback → 内置快照），
// 不发起任何网络请求。冷启动预算耗尽时用它立即建 transport，
// 避免“兜底”分支再串行跑一轮 2×12s 实时拉新把预算吃光
// （2027-01-01 292 复盘：default 分支误调 loadECHConfigWithFallbacksContext
// 会在 Background ctx 下重跑完整拉新，等于没有预算）。
func localECHFallback(host string) ([]byte, string) {
	cachePathMu.RLock()
	cp := cachePath
	cachePathMu.RUnlock()
	if cp != "" {
		if b, ok := loadPublicECHCache(cp, host); ok && len(b) > 0 {
			return b, "disk cache (live fetch failed)"
		}
	}
	mu.Lock()
	fb := append([]byte(nil), fallbackECH...)
	mu.Unlock()
	if len(fb) > 0 {
		return fb, "operator fallback"
	}
	if b, err := base64.StdEncoding.DecodeString(builtinCFECHConfigB64); err == nil && len(b) > 0 {
		return b, "built-in cloudflare public key"
	}
	return nil, "no ECHConfigList available"
}

func loadECHConfigWithFallbacksContext(ctx context.Context, host, doh string) ([]byte, string) {
	cachePathMu.RLock()
	cp := cachePath
	cachePathMu.RUnlock()

	// 2026-12-31 用户要求：每次打开 App / 每次启动 Go 代理都优先实时
	// 拉取最新 ECHConfigList（公钥会轮换，内置快照/落盘缓存只作兜底，
	// 不能当长期配置）。顺序：
	//   1. 实时拉取 cloudflare-ech.com（多 DoH 端点，单次查询总超时
	//      dohTimeout=5s 封顶，失败不无限阻塞首次打开）
	//   2. 实时拉取目标自身 HTTPS ech=
	//   3. 落盘缓存（5h TTL）
	//   4. operator fallback
	//   5. 内置快照
	// 拉取成功立即落盘更新缓存并用于本次握手；server retry_configs
	// 在握手被拒时仍会兜底并回写缓存（见 hostDialContext）。

	// 1. 实时拉取 Cloudflare 官方 ECH 公钥(适用所有 CF 站点)。
	if doh != "" {
		if b, err := fetchECHViaDoHContext(ctx, cloudflareECHHost, doh); err == nil && len(b) > 0 {
			return b, "cloudflare-ech.com (live fetch at startup)"
		}
	}

	// 2. 实时拉取目标自身 HTTPS 记录的 ech=。
	if doh != "" {
		if b, err := fetchECHViaDoHContext(ctx, host, doh); err == nil && len(b) > 0 {
			return b, "target HTTPS ech= (live fetch at startup)"
		}
	}

	// 3. 落盘缓存兜底（实时拉取全部失败时才用）。
	if cp != "" {
		if b, ok := loadPublicECHCache(cp, host); ok && len(b) > 0 {
			return b, "disk cache (live fetch failed)"
		}
	}

	// 4. operator fallback。
	mu.Lock()
	defer mu.Unlock()
	if len(fallbackECH) > 0 {
		b := append([]byte(nil), fallbackECH...)
		// 同内置快照口径:静态兜底值不落盘,避免被后续启动当缓存复用;
		// 只有实时拉取成功的值才配落盘(用户策略:每次打开拉新并存)。
		noteLog("ech.operator_fallback host=%s bytes=%d note=static fallback used once, NOT cached", host, len(b))
		return b, "operator fallback"
	}

	// 5. 内置 Cloudflare 公共公钥(最后兜底)。
	// 部分区域封禁 cloudflare-ech.com 的 IP / 干扰 DoH,导致上面 1-4 全失败。
	// 内置快照保证 AS13335 主机仍能发起 ECH 握手;但公钥会轮换,
	// 内置值过期后须靠实时拉取/retry_configs 自愈(握手被拒时自动更新),
	// 绝不能只靠更新内置快照长期维持。
	// 2027-01-01 用户策略修正:内置快照只许本次试一次,绝不落盘——落盘后
	// 后续启动会把它当"缓存值"复用,等于把已轮换失效的快照固化 5 小时,
	// 与"每次打开拉新、超时拉新"直接冲突。实时拉取成功才落盘。
	if b, err := base64.StdEncoding.DecodeString(builtinCFECHConfigB64); err == nil && len(b) > 0 {
		noteLog("ech.builtin_fallback host=%s bytes=%d note=built-in snapshot used once, NOT cached", host, len(b))
		return b, "built-in cloudflare public key"
	}
	return nil, "no ECHConfigList available"
}

// isProtectedHost 判断 host 是否为 ECH 受保护域：Start 传入的主目标
// 本身或其子域（AO3 为 archiveofourown.org 与 www.archiveofourown.org）。
// 受保护域绝不降级明文 SNI 普通 TLS——降级会暴露真实 SNI 触发
// Cloudflare Challenge 死循环（echDialContext 旧注释，2026-12-31 真机
// 日志 "plain TLS handshake failed" 证明通用路径曾违反此约束）。
func isProtectedHost(host string) bool {
	hostsMu.Lock()
	root := primaryTarget
	hostsMu.Unlock()
	h := strings.ToLower(strings.TrimSpace(host))
	if root == "" {
		return h == "archiveofourown.org" || strings.HasSuffix(h, ".archiveofourown.org")
	}
	return h == root || strings.HasSuffix(h, "."+root)
}

// refreshECHConfig 强制绕过磁盘缓存重新拉取 ECH 配置（cloudflare-ech.com →
// 目标自身 ech= → operator fallback → 内置快照），并落盘更新缓存。
// ECH 握手失败（证书校验失败/未接受/被拒无 retry）后调用，返回新配置。
// 注意：内置快照本身也可能已被轮换失效，刷新后仍须以握手结果为准。
// 单航班：并发调用时只执行一次拉取，其余等待复用同一次结果。
func refreshECHConfig(host string) ([]byte, string) {
	return refreshECHConfigContext(context.Background(), host)
}

// echRefreshCache 是单航班刷新结果的短 TTL 缓存：并发请求在同一次刷新
// 期间排队等待后，旧逻辑拿到锁仍会再跑一遍完整拉新（2 路 HTTPS × 12s），
// 排队者实际等待 = 等待 + 自己的完整拉新，串行放大（2027-01-01 292 复盘）。
// 现在锁内先查缓存：TTL(10s) 内的结果直接复用；实时拉新成功才写入
// 缓存（静态兜底不写，口径与落盘一致），保证“超时立即拉新”不被缓存吞掉
// —— 超时发生在 TTL 之外或缓存为空时仍会真实拉新。
var (
	echRefreshMu2      sync.Mutex
	echRefreshCached   []byte
	echRefreshSrc      string
	echRefreshCachedAt time.Time
)

const echRefreshCacheTTL = 10 * time.Second

func echRefreshCacheGet(host string) ([]byte, string, bool) {
	echRefreshMu2.Lock()
	defer echRefreshMu2.Unlock()
	if len(echRefreshCached) == 0 || time.Since(echRefreshCachedAt) >= echRefreshCacheTTL {
		return nil, "", false
	}
	return append([]byte(nil), echRefreshCached...), echRefreshSrc, true
}

func echRefreshCachePut(b []byte, src string) {
	if len(b) == 0 {
		return
	}
	// 静态兜底来源不入缓存：与落盘口径一致，避免把一次拉新失败固化 10s。
	if strings.Contains(src, "operator fallback") || strings.Contains(src, "built-in") {
		return
	}
	echRefreshMu2.Lock()
	echRefreshCached = append([]byte(nil), b...)
	echRefreshSrc = src
	echRefreshCachedAt = time.Now()
	echRefreshMu2.Unlock()
}

func refreshECHConfigContext(ctx context.Context, host string) ([]byte, string) {
	select {
	case echRefreshMu <- struct{}{}:
		defer func() { <-echRefreshMu }()
	case <-ctx.Done():
		return nil, "refresh canceled: " + ctx.Err().Error()
	}
	if b, src, ok := echRefreshCacheGet(host); ok {
		noteLog("ech.refresh.cache_hit host=%s src=%s note=reuse recent forced refresh", host, src)
		return b, src + " (refresh cache)"
	}
	b, src := refreshECHConfigLockedContext(ctx, host)
	echRefreshCachePut(b, src)
	return b, src
}
func refreshECHConfigLocked(host string) ([]byte, string) {
	return refreshECHConfigLockedContext(context.Background(), host)
}
func refreshECHConfigLockedContext(ctx context.Context, host string) ([]byte, string) {
	hostsMu.Lock()
	doh := activeDoH
	hostsMu.Unlock()
	// 2027-01-01 修复：旧逻辑在 DoH 拉取全部失败时回落内置快照并
	// storePublicECHCache 落盘——内置快照本身可能已被轮换失效，
	// 落盘后 5h 内 loadECHConfigWithFallbacks 的"落盘缓存兜底"会先于
	// 实时拉取失败后的兜底被命中、且每次启动都把失效值当缓存复用，
	// 等于把一次失败固化 5 小时。现在：强制刷新失败只返回内置值
	// 供本次握手试一次（source 明确标注 built-in fallback），不落盘；
	// 并打 doh.query.failed 日志（旧代码 fetchECHViaDoH 失败静默吞掉，
	// 真机上连"no DoH endpoint configured"都看不到来源）。
	fetched := false
	if strings.TrimSpace(doh) == "" {
		noteLog("ech.refresh.failed host=%s err=no DoH endpoint configured (activeDoH empty)", host)
	} else {
		if b, err := fetchECHViaDoHContext(ctx, cloudflareECHHost, doh); err == nil && len(b) > 0 {
			return b, "cloudflare-ech.com (forced refresh)"
		} else {
			noteLog("ech.refresh.live_fetch_failed host=%s via=cloudflare-ech.com err=%v", host, err)
		}
		if b, err := fetchECHViaDoHContext(ctx, host, doh); err == nil && len(b) > 0 {
			return b, "target HTTPS ech= (forced refresh)"
		} else {
			noteLog("ech.refresh.live_fetch_failed host=%s via=target err=%v", host, err)
		}
		fetched = true
	}
	_ = fetched
	mu.Lock()
	fb := append([]byte(nil), fallbackECH...)
	mu.Unlock()
	if len(fb) > 0 {
		// 静态兜底不落盘(同 loadECHConfigWithFallbacks 第 4 级口径):
		// 落盘后下次启动会优先命中它当"缓存值",把一次拉新失败固化。
		noteLog("ech.refresh.static_fallback host=%s source=operator fallback bytes=%d note=NOT cached", host, len(fb))
		return fb, "operator fallback (forced refresh)"
	}
	if b, err := base64.StdEncoding.DecodeString(builtinCFECHConfigB64); err == nil && len(b) > 0 {
		// 不落盘：内置快照可能已轮换失效，落盘会让 loadECHConfigWithFallbacks
		// 的磁盘缓存兜底在后续启动时优先于实时拉取命中失效值。
		noteLog("ech.refresh.static_fallback host=%s source=built-in snapshot bytes=%d note=NOT cached", host, len(b))
		return b, "built-in cloudflare public key (forced refresh)"
	}
	return nil, "no ECHConfigList available after refresh"
}

func loadECHConfig(host, echB64, doh, cachePath string) ([]byte, string, error) {
	if strings.TrimSpace(echB64) != "" {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(echB64))
		if err != nil {
			return nil, "", fmt.Errorf("ech base64: %w", err)
		}
		return b, "flag", nil
	}
	if strings.TrimSpace(doh) != "" {
		if b, err := fetchECHViaDoH(host, doh); err == nil && len(b) > 0 {
			if cachePath != "" {
				storePublicECHCache(cachePath, host, b)
			}
			return b, "DoH", nil
		} else if cachePath != "" {
			if cached, ok := loadPublicECHCache(cachePath, host); ok {
				return cached, fmt.Sprintf("public cache (DoH failed: %v)", err), nil
			}
		}
	}
	return nil, "", errors.New("no ECH HTTPS record available")
}

func tlsVersionName(v uint16) string {
	switch v {
	case utls.VersionTLS13:
		return "1.3"
	case utls.VersionTLS12:
		return "1.2"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}
