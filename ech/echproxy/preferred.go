package echproxy

// CF IP 三阶段优选（2026-08-15 用户方案，10s 内完成；种子 2027-01-02
// 按用户原方案改回 wto.org）：
//   1. 以 wto.org（Cloudflare 代理的官方站点，IP 长期稳定且有域名绑定）
//      经现有 DoH 链路解析到的 A 记录为种子，在其 /24 段内采样
//      （同段 IP 信誉与种子同级）→ 并发 TCP connect 延迟排序
//      （2s 预算）→ 取延迟最低 10 个
//   2. 绑定 speed.cloudflare.com 下载测速（8s 预算）→ 取吞吐最高 3 个
//      （首选稳定连接基础，备用防单点）
//   3. 结果缓存到 cachePath/ipscan-wto-v2.json（12h TTL，文件名带种子
//      版本，旧全段随机缓存 ipscan.json 不再被读）：下次启动直接复用，
//      不再重扫；连接全失败时清缓存重扫（dial 层触发）。
//
// 为什么不用全 AS13335 随机采样（旧方案，已废弃）：随机采样会命中无
// 任何域名绑定的专用/受限段 IP（如 108.162.192.0/18），这类 IP 对
// archiveofourown.org 直接回 Edge IP Restricted（Error 1034）——
// 2027-01-02 真机诊断实锤（108.162.192.92）。wto.org 种子所在 /24
// 是正常网站流量段，采样 IP 有同段域名绑定，不会落进受限专用段。
// 优选结果只作兜底殿后（官方解析 IP 优先，见 Start 调用点），
// 1188235 的逐 IP 拉黑冷却换 IP 逻辑继续作安全网。

import (
	"bufio"
	"context"
	"encoding/json"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
)

const (
	// speed.cloudflare.com 下载测速端点（CF 官方，国内可达）
	speedTestURL = "https://speed.cloudflare.com/__down?bytes=200000"
	// 延迟筛选用 TCP 端口（移动端无 root 不能 ICMP ping，TCP connect 耗时 ≈ RTT）
	probePort = "443"
	// IP 缓存有效期
	ipCacheTTL = 12 * time.Hour
)

// --- 1. 采样 50 个不同网段 ------------------------------------------------

// wtoSeedHost 是优选种子的来源域名（用户 2027-01-02 纠正：一开始
// 就定的 wto.org 方案）。种子 IP 必须同时满足：经现有 DoH 链路解析
// 得到、且属于 AS13335（isCloudflareAS13335），不满足不采用。
const wtoSeedHost = "wto.org"

// ipCacheSeedVersion 是优选缓存的种子版本：写入缓存文件并与读方核对，
// 版本不符视为旧缓存直接失效（旧全段随机种子那批 IP 不得复用）。
const ipCacheSeedVersion = "wto-v2"

// sampleFromSeedSubnets 从种子 IP 的 /24 段内采样 n 个不同 IP（排除
// .0/.255 与种子 IP 本身）。只在种子自身 /24 内扩展，不跨段——跨进
// 专用/受限段正是旧全段随机采样撞 Edge IP Restricted 的根因。
func sampleFromSeedSubnets(seedIPs []string, n int, rng *rand.Rand) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range seedIPs {
		ip := net.ParseIP(strings.TrimSpace(s))
		if ip == nil || ip.To4() == nil {
			continue
		}
		v4 := ip.To4()
		var candidates []net.IP
		for i := 1; i < 255; i++ {
			cand := net.IPv4(v4[0], v4[1], v4[2], byte(i))
			key := cand.String()
			if cand.Equal(v4) || seen[key] {
				continue
			}
			seen[key] = true
			candidates = append(candidates, cand)
		}
		rng.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
		need := n - len(out)
		if need <= 0 {
			break
		}
		if len(candidates) > need {
			candidates = candidates[:need]
		}
		for _, c := range candidates {
			out = append(out, c.String())
		}
	}
	return out
}

// --- 2. TCP connect 延迟排序（2s 预算） -----------------------------------

// latencySort 并发测 TCP connect 延迟，按 RTT 升序返回前 n 个。
// 单 IP connect 超时 1s，50 个并发 → 2s 内完成。
func latencySort(ips []string, n int) []string {
	type res struct {
		ip string
		ms int64
	}
	ch := make(chan res, len(ips))
	var wg sync.WaitGroup
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			start := time.Now()
			d := &net.Dialer{Timeout: 1 * time.Second}
			conn, err := d.Dial("tcp", net.JoinHostPort(ip, probePort))
			if err != nil {
				return
			}
			conn.Close()
			ch <- res{ip, time.Since(start).Milliseconds()}
		}(ip)
	}
	wg.Wait()
	close(ch)
	var list []res
	for r := range ch {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ms < list[j].ms })
	if len(list) > n {
		list = list[:n]
	}
	out := make([]string, len(list))
	for i, r := range list {
		out[i] = r.ip
	}
	return out
}

// --- 3. speed.cloudflare.com 下载测速（8s 预算） ---------------------------

// speedTestIP 直连候选 IP 下载 speed.cloudflare.com 测速文件，返回吞吐 B/s。
// TLS SNI=speed.cloudflare.com（普通 TLS 即可，该域未被墙）。
func speedTestIP(ip string, timeout time.Duration) (int64, bool) {
	start := time.Now()
	d := &net.Dialer{Timeout: timeout}
	conn, err := d.Dial("tcp", net.JoinHostPort(ip, probePort))
	if err != nil {
		return 0, false
	}
	// 测速也走 Chrome ClientHello，与主链路指纹一致（避免测速流量
	// 呈现 Go 标准库指纹）。
	tc := utls.UClient(conn, &utls.Config{ServerName: "speed.cloudflare.com", MinVersion: utls.VersionTLS12, NextProtos: []string{"http/1.1"}}, utls.HelloChrome_131)
	hctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		tc.Close()
		return 0, false
	}
	// ⚠️ 读超时保护：speed.cloudflare.com keep-alive 不主动关连接，
	// 响应体读完后 br.Read 等 EOF 会永久阻塞（hctx 只管握手不管读）。
	tc.SetReadDeadline(time.Now().Add(timeout))
	// HTTP GET 测速文件
	req, _ := http.NewRequestWithContext(hctx, "GET", speedTestURL, nil)
	req.Host = "speed.cloudflare.com"
	req.Header.Set("User-Agent", browserUserAgent())
	req.Header.Set("Accept", "*/*")
	if err := req.Write(tc); err != nil {
		tc.Close()
		return 0, false
	}
	// 解析响应头 + 读 body（最多 timeout 内读多少算多少）
	br := bufio.NewReader(tc)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(statusLine, "HTTP/1.1 200") && !strings.HasPrefix(statusLine, "HTTP/2 200") {
		tc.Close()
		return 0, false
	}
	// 跳过响应头到空行
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			tc.Close()
			return 0, false
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	// 读 body（预算内尽量多读）
	readBytes := int64(0)
	buf := make([]byte, 32*1024)
	for {
		n, err := br.Read(buf)
		readBytes += int64(n)
		if err != nil {
			break
		}
		if time.Since(start) >= timeout {
			break
		}
	}
	tc.Close()
	elapsed := time.Since(start).Seconds()
	if elapsed <= 0 || readBytes <= 0 {
		return 0, false
	}
	return int64(float64(readBytes) / elapsed), true
}

// speedSort 并发测速 top 候选（8s 预算内），按吞吐降序取前 n 个。
func speedSort(ips []string, n int, budget time.Duration) []string {
	if len(ips) == 0 {
		return nil
	}
	type res struct {
		ip  string
		bps int64
	}
	perTimeout := budget / time.Duration(len(ips))
	if perTimeout < time.Second {
		perTimeout = time.Second
	}
	if perTimeout > 4*time.Second {
		perTimeout = 4 * time.Second
	}
	ch := make(chan res, len(ips))
	var wg sync.WaitGroup
	for _, ip := range ips {
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			bps, ok := speedTestIP(ip, perTimeout)
			if ok {
				ch <- res{ip, bps}
			}
		}(ip)
	}
	wg.Wait()
	close(ch)
	var list []res
	for r := range ch {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].bps > list[j].bps })
	if len(list) > n {
		list = list[:n]
	}
	out := make([]string, len(list))
	for i, r := range list {
		out[i] = r.ip
	}
	return out
}

// --- 缓存（12h TTL，下次启动复用） ----------------------------------------

type ipCache struct {
	IPs  []string `json:"ips"`
	TS   int64    `json:"ts"`
	Seed string   `json:"seed"`
}

func ipCachePath(cachePath string) string {
	if cachePath == "" {
		return ""
	}
	// 文件名带种子版本：旧 ipscan.json（全段随机种子）永不被读，
	// 108.162.192.92 那批坏 IP 随旧缓存一起失效。
	return filepath.Join(cachePath, "ipscan-"+ipCacheSeedVersion+".json")
}

// readIPCache 读缓存（TTL 内且 seed 版本一致返回 IP；版本不符/过期/
// 损坏返回 nil。旧 ipscan.json 因文件名不同根本不会被读到）。
func readIPCache(cachePath string) []string {
	p := ipCachePath(cachePath)
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var c ipCache
	if json.Unmarshal(b, &c) != nil || len(c.IPs) == 0 {
		return nil
	}
	if c.Seed != ipCacheSeedVersion {
		noteLog("preferred IP cache ignored: seed=%q want %q (stale seed generation)", c.Seed, ipCacheSeedVersion)
		return nil
	}
	if time.Since(time.Unix(c.TS, 0)) > ipCacheTTL {
		return nil
	}
	return c.IPs
}

// writeIPCache 写缓存。
func writeIPCache(cachePath string, ips []string) {
	p := ipCachePath(cachePath)
	if p == "" || len(ips) == 0 {
		return
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	b, _ := json.Marshal(ipCache{IPs: ips, TS: time.Now().Unix(), Seed: ipCacheSeedVersion})
	os.WriteFile(p, b, 0o644)
}

// clearIPCache 清缓存（连接失败重扫时调用）。
func clearIPCache(cachePath string) {
	p := ipCachePath(cachePath)
	if p == "" {
		return
	}
	os.Remove(p)
}

// --- 主流程 ---------------------------------------------------------------

// resolveWtoSeedIPs 经现有 DoH 链路解析 wto.org 的 A 记录，只采用
// AS13335 的 IPv4（优选链路只处理 IPv4/443；AAAA 仅记录不入池）。
// doh 为空串时用 defaultDoH 兜底（与 Start 的 effDoH 同口径）。
// 解析失败/无 AS13335 种子返回 nil，上层返回空优选（只用官方 IP，
// fail-closed 语义不变：绝不回退全段随机采样）。
func resolveWtoSeedIPs(doh string) []string {
	endpoint := strings.TrimSpace(doh)
	if endpoint == "" {
		endpoint = defaultDoH
	}
	ctx, cancel := context.WithTimeout(context.Background(), dohQueryBudget)
	defer cancel()
	ips, err := resolveViaDoHContext(ctx, wtoSeedHost, endpoint)
	if err != nil {
		noteLog("preferred IP seed=wto.org resolve failed: %v (no fallback sampling)", err)
		return nil
	}
	var seeds []string
	var v6 []string
	for _, ip := range ips {
		parsed := net.ParseIP(strings.TrimSpace(ip))
		if parsed == nil {
			continue
		}
		if parsed.To4() != nil {
			if isCloudflareAS13335(ip) {
				seeds = append(seeds, parsed.To4().String())
			} else {
				noteLog("preferred IP seed=wto.org skip non-AS13335 %s", ip)
			}
		} else {
			v6 = append(v6, ip)
		}
	}
	noteLog("preferred IP seed=wto.org ips=%v aaaa=%v", seeds, v6)
	return seeds
}

// optimizeFastIPs 三阶段优选入口（同步，≤10s）：
//
//	有缓存(12h 且 seed 版本一致) → 直接返回；无缓存 → 经 DoH 解析
//	wto.org 种子（AS13335 才采用）→ 种子 /24 内采样 100 个 →
//	2s 延迟排序 top10 + 8s 下载测速 top3 → 写缓存（带 seed 版本）。
//	种子解析失败直接返回 nil（只用官方 IP），禁止全段随机采样兜底。
func optimizeFastIPs(cachePath string, doh string) []string {
	// 0. 缓存优先
	if cached := readIPCache(cachePath); len(cached) > 0 {
		noteLog("preferred IP scan: cache hit seed=%s ips=%v", ipCacheSeedVersion, cached)
		return cached
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	// 1. 候选采样：wto.org 种子 /24 内采样（用户原方案）。种子解析
	// 失败绝不回退全 AS13335 随机采样——那是 108.162.192.92 受限
	// IP 的来源（2027-01-02 真机实锤）。
	seeds := resolveWtoSeedIPs(doh)
	if len(seeds) == 0 {
		return nil
	}
	cands := sampleFromSeedSubnets(seeds, 100, rng)
	if len(cands) == 0 {
		return nil
	}
	// 2. 延迟排序（2s 预算）取 top10
	top := latencySort(cands, 10)
	if len(top) == 0 {
		return nil
	}
	// 3. 下载测速（8s 预算）取 top3
	fast := speedSort(top, 3, 8*time.Second)
	if len(fast) == 0 {
		return nil
	}
	writeIPCache(cachePath, fast)
	noteLog("preferred IP scan done seed=wto.org seeds=%v ips=%v", seeds, fast)
	return fast
}
