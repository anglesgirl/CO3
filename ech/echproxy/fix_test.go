package echproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestECHTimeoutClassification(t *testing.T) {
	if !isTimeoutError(context.DeadlineExceeded) {
		t.Fatal("context deadline must trigger immediate ECH refresh")
	}
	if !isTimeoutError(&net.DNSError{IsTimeout: true}) {
		t.Fatal("net timeout must trigger immediate ECH refresh")
	}
	if !isTimeoutError(errors.New("tls handshake timeout")) {
		t.Fatal("handshake timeout text must trigger immediate ECH refresh")
	}
	if isTimeoutError(errors.New("ECH rejected by server")) {
		t.Fatal("ordinary ECH rejection is not a timeout")
	}
}

func TestPublicECHCacheRoundTrip(t *testing.T) {
	path := t.TempDir() + "/ech.json"
	want := []byte{1, 2, 3, 4}
	storePublicECHCache(path, "archiveofourown.org", want)
	got, ok := loadPublicECHCache(path, "archiveofourown.org")
	if !ok || string(got) != string(want) {
		t.Fatalf("cache round trip got %v, ok=%v; want %v", got, ok, want)
	}
}

func TestIsProtectedHost(t *testing.T) {
	hostsMu.Lock()
	primaryTarget = "archiveofourown.org"
	hostsMu.Unlock()
	for _, c := range []struct {
		h    string
		want bool
	}{
		{"archiveofourown.org", true}, {"www.archiveofourown.org", true}, {"WWW.ArchiveOfOurOwn.ORG", true},
		{"api.example.com", false}, {"evilarchiveofourown.org", false}, {"archiveofourown.org.evil.com", false},
	} {
		if got := isProtectedHost(c.h); got != c.want {
			t.Errorf("isProtectedHost(%q)=%v want %v", c.h, got, c.want)
		}
	}
}
func TestBuiltinSnapshotCurrent(t *testing.T) {
	b, err := base64.StdEncoding.DecodeString(builtinCFECHConfigB64)
	if err != nil || len(b) == 0 {
		t.Fatalf("builtin decode: %v len=%d", err, len(b))
	}
	// 2027-01-01 live 值：cloudflare-dns.com / one.one.one.one /
	// dns.google / 三个 cloudflare-gateway 端点对 cloudflare-ech.com 与
	// archiveofourown.org 给出的 ech= 全部一致；2026-12-31 晚间值
	// AEX+DQBBCAAgACDi... 已于 2027-01-01 真机证实轮换失效。03:34Z 值
	// (AEX+DQBB4AAgACAb...) 在同日晚间约 10:00Z 再次轮换失效(真机诊断
	// 握手回落 cloudflare-ech.com 证书),下值经六端点复核一致。
	want := "AEX+DQBBNgAgACDxwiY3rIgLHE5qjRHYE9Rs3Zv6XHE3i3BybvqbVRqJSQAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA="
	if builtinCFECHConfigB64 != want {
		t.Errorf("builtin snapshot outdated, got %s", builtinCFECHConfigB64)
	}
}

// 强制刷新在无 DoH 端点时必须走内置兜底且不得落盘——旧逻辑把已轮换失效的
// 内置快照写进 5h 磁盘缓存，后续启动 loadECHConfigWithFallbacks 会优先
// 命中该失效值（2027-01-01 真机根因之一）。
func TestRefreshNoDoHUsesBuiltinWithoutCaching(t *testing.T) {
	dir := t.TempDir()
	cp := dir + "/ech.json"
	hostsMu.Lock()
	activeDoH = ""
	hostsMu.Unlock()
	cachePathMu.Lock()
	cachePath = cp
	cachePathMu.Unlock()
	b, src := refreshECHConfigLocked("archiveofourown.org")
	if len(b) == 0 {
		t.Fatalf("expected builtin fallback, got source=%q", src)
	}
	if !contains(src, "built-in") {
		t.Fatalf("source should be builtin fallback, got %q", src)
	}
	if _, ok := loadPublicECHCache(cp, "archiveofourown.org"); ok {
		t.Fatal("builtin fallback must not be persisted to disk cache")
	}
}
func TestHostDialProtectedFailClosed(t *testing.T) {
	hostsMu.Lock()
	primaryTarget = "archiveofourown.org"
	activeDoH = ""
	hostsMu.Unlock()
	// 指向不可达 IP + 无效 ECH 配置：受保护域必须 fail-closed，
	// 错误信息不得是 plain TLS 降级路径的 "plain TLS handshake failed"。
	hc := &hostConf{ips: []string{"127.0.0.1"}, as13335: true, ech: []byte{0, 1, 2, 3}}
	fn := hostDialContext("archiveofourown.org", hc, false)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, err := fn(ctx, "tcp", "archiveofourown.org:443")
	if err == nil {
		conn.Close()
		t.Fatal("expected fail-closed error for protected host with unreachable upstream")
	}
	t.Logf("fail-closed error: %v", err)
	if got := err.Error(); contains(got, "plain TLS handshake failed") {
		t.Errorf("protected host must not downgrade to plain TLS, got: %s", got)
	}
	_ = net.IPv4len
}
func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func TestHostConfECHConcurrentAccess(t *testing.T) {
	hc := &hostConf{}
	hc.setECH([]byte{1, 2, 3})
	if got := hc.getECH(); len(got) != 3 || got[0] != 1 {
		t.Fatalf("getECH after setECH = %v", got)
	}
	hc.setECH([]byte{9})
	if got := hc.getECH(); len(got) != 1 || got[0] != 9 {
		t.Fatalf("getECH after overwrite = %v", got)
	}
	// 返回的是拷贝，外部改动不应污染内部
	g := hc.getECH()
	g[0] = 42
	if hc.getECH()[0] != 9 {
		t.Fatal("getECH must return a copy")
	}
}

func TestECHCachePersistenceUsesSourceNotBytes(t *testing.T) {
	if !shouldPersistECHSource("cloudflare-ech.com (live fetch at startup)") {
		t.Fatal("live fetch must be persisted")
	}
	if !shouldPersistECHSource("server retry_configs") {
		t.Fatal("server retry_configs must be persisted")
	}
	for _, source := range []string{
		"operator fallback",
		"operator fallback (forced refresh)",
		"built-in cloudflare public key",
		"disk cache (live fetch failed)",
	} {
		if shouldPersistECHSource(source) {
			t.Fatalf("source %q must not be persisted", source)
		}
	}
}

func TestRefreshECHConfigContextCanceledWhileWaiting(t *testing.T) {
	// Occupy the single-flight slot so this call tests cancellable lock waiting,
	// without performing any network operation.
	echRefreshMu <- struct{}{}
	defer func() { <-echRefreshMu }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, source := refreshECHConfigContext(ctx, "archiveofourown.org")
	if got != nil {
		t.Fatalf("canceled refresh returned config: %v", got)
	}
	if !contains(source, "refresh canceled") {
		t.Fatalf("canceled refresh source = %q", source)
	}
}

func TestECHRefreshCachePutGet(t *testing.T) {
	// Reset cache state.
	echRefreshMu2.Lock()
	echRefreshCached = nil
	echRefreshSrc = ""
	echRefreshCachedAt = time.Time{}
	echRefreshMu2.Unlock()
	echRefreshCachePut([]byte{1, 2, 3}, "cloudflare-ech.com (forced refresh)")
	b, src, ok := echRefreshCacheGet("archiveofourown.org")
	if !ok || len(b) != 3 || b[0] != 1 {
		t.Fatalf("refresh cache get got %v src=%q ok=%v", b, src, ok)
	}
	if src != "cloudflare-ech.com (forced refresh)" {
		t.Fatalf("refresh cache src = %q", src)
	}
	// Static fallbacks must never be cached (would solidify a failed fetch).
	echRefreshCachePut([]byte{9}, "built-in cloudflare public key (forced refresh)")
	b2, _, ok2 := echRefreshCacheGet("archiveofourown.org")
	if !ok2 || len(b2) != 3 {
		t.Fatalf("static fallback polluted cache: %v ok=%v", b2, ok2)
	}
	// Expired entry must miss.
	echRefreshMu2.Lock()
	echRefreshCachedAt = time.Now().Add(-echRefreshCacheTTL - time.Second)
	echRefreshMu2.Unlock()
	if _, _, ok3 := echRefreshCacheGet("archiveofourown.org"); ok3 {
		t.Fatal("expired refresh cache must miss")
	}
}

func TestLocalECHFallbackReturnsBuiltin(t *testing.T) {
	// Ensure no disk cache interferes: point cachePath at empty temp dir path
	// that does not exist yet, so loadPublicECHCache misses and builtin wins.
	oldPath := cachePath
	cachePathMu.Lock()
	cachePath = t.TempDir() + "/nonexistent-ech-cache.json"
	cachePathMu.Unlock()
	defer func() {
		cachePathMu.Lock()
		cachePath = oldPath
		cachePathMu.Unlock()
	}()
	mu.Lock()
	oldFb := fallbackECH
	fallbackECH = nil
	mu.Unlock()
	defer func() {
		mu.Lock()
		fallbackECH = oldFb
		mu.Unlock()
	}()
	b, src := localECHFallback("archiveofourown.org")
	if len(b) != 71 {
		t.Fatalf("local fallback len = %d, want 71 (src=%q)", len(b), src)
	}
	if src != "built-in cloudflare public key" {
		t.Fatalf("local fallback src = %q", src)
	}
}

func TestDrainLogsKeepsTail(t *testing.T) {
	logRingMu.Lock()
	logRing = nil
	logRingMu.Unlock()
	for i := 0; i < 80; i++ {
		noteLog("tail-test-%d", i)
	}
	out := DrainLogs()
	if !contains(out, "tail-test-79") {
		t.Fatal("drain must return latest line")
	}
	snap := SnapshotLogs()
	if !contains(snap, "tail-test-79") {
		t.Fatalf("snapshot after drain must keep tail, got %q", snap[:min(200, len(snap))])
	}
	logRingMu.Lock()
	logRing = nil
	logRingMu.Unlock()
}

func TestDomesticDoHEndpointRefused(t *testing.T) {
	for _, ep := range []string{
		"https://dns.alidns.com/dns-query",
		"https://doh.pub/dns-query",
		"https://doh.360.cn/dns-query",
		"https://223.5.5.5/dns-query",
		"https://119.29.29.29/dns-query",
	} {
		if !isDomesticDoHEndpoint(ep) {
			t.Fatalf("domestic endpoint not refused: %s", ep)
		}
		if ips := resolveDoHHostIPs(ep); len(ips) != 0 {
			t.Fatalf("domestic endpoint got seed IPs %v: %s", ips, ep)
		}
	}
	if isDomesticDoHEndpoint("https://example.cloudflare-gateway.com/dns-query") {
		t.Fatal("gateway endpoint must not be treated as domestic")
	}
	if ips := resolveDoHHostIPs("https://dns.alidns.com/dns-query,https://example.cloudflare-gateway.com/dns-query"); len(ips) == 0 {
		t.Fatal("gateway seed IPs expected after skipping domestic endpoint")
	}
	if ips := resolveDoHHostIPs("https://unknown.example.com/dns-query"); len(ips) != 0 {
		t.Fatalf("unknown endpoint host must fail closed, got %v", ips)
	}
}

func TestDialCandidatesNoSystemDNS(t *testing.T) {
	mu.Lock()
	oldCustom, oldUp := customIPs, upstreamIPs
	customIPs, upstreamIPs = nil, nil
	mu.Unlock()
	defer func() {
		mu.Lock()
		customIPs, upstreamIPs = oldCustom, oldUp
		mu.Unlock()
	}()
	if got := dialCandidates("archiveofourown.org:443"); len(got) != 0 {
		t.Fatalf("no IP candidates must stay empty (fail-closed), got %v", got)
	}
}

func TestIsEdgeRestricted(t *testing.T) {
	if !isEdgeRestricted("<title>Edge IP Restricted | archiveofourown.org | Cloudflare</title>") {
		t.Fatal("Edge IP Restricted title must be detected")
	}
	if isEdgeRestricted("<title>Just a moment...</title>") {
		t.Fatal("challenge page must not be classified as edge restricted")
	}
	if isEdgeRestricted("") {
		t.Fatal("empty body must not be edge restricted")
	}
}

func TestFilterBlocked(t *testing.T) {
	hc := &hostConf{}
	cands := []string{"1.1.1.1:443", "2.2.2.2:443", "3.3.3.3:443"}
	hc.blockEdgeIP("2.2.2.2:443")
	got := hc.filterBlocked(cands)
	if len(got) != 2 || got[0] != "1.1.1.1:443" || got[1] != "3.3.3.3:443" {
		t.Fatalf("blocked IP must be skipped, got %v", got)
	}
	// 全部冷却时 fail-open：只保留最早到期的一个，绝不断网。
	hc.blockEdgeIP("1.1.1.1:443")
	hc.blockEdgeIP("3.3.3.3:443")
	got = hc.filterBlocked(cands)
	if len(got) != 1 {
		t.Fatalf("all blocked must keep exactly one candidate, got %v", got)
	}
	// 单候选原样返回（冷却也不能把唯一线路删光）。
	if got := hc.filterBlocked([]string{"2.2.2.2:443"}); len(got) != 1 {
		t.Fatalf("single candidate must pass through, got %v", got)
	}
}

func TestSampleFromSeedSubnetsStaysInSeedSlash24(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	seeds := []string{"172.64.146.66", "104.18.41.190"}
	got := sampleFromSeedSubnets(seeds, 100, rng)
	if len(got) == 0 {
		t.Fatal("seed sampling must produce candidates")
	}
	for _, ip := range got {
		p := net.ParseIP(ip)
		if p == nil || p.To4() == nil {
			t.Fatalf("candidate %s not IPv4", ip)
		}
		v4 := p.To4()
		inSeed := (v4[0] == 172 && v4[1] == 64 && v4[2] == 146) || (v4[0] == 104 && v4[1] == 18 && v4[2] == 41)
		if !inSeed {
			t.Fatalf("candidate %s escaped seed /24 (full-AS random sampling regression)", ip)
		}
		if v4[3] == 0 || v4[3] == 255 {
			t.Fatalf("candidate %s is network/broadcast address", ip)
		}
	}
}

func TestIPCacheSeedVersionInvalidatesOldCache(t *testing.T) {
	dir := t.TempDir()
	// 旧格式缓存（无 seed 字段）写在新路径也不得被接受。
	p := ipCachePath(dir)
	b, _ := json.Marshal(map[string]any{"ips": []string{"108.162.192.92"}, "ts": time.Now().Unix()})
	os.WriteFile(p, b, 0o644)
	if got := readIPCache(dir); len(got) != 0 {
		t.Fatalf("legacy cache without seed must be rejected, got %v", got)
	}
	// 新格式写入后可读回，且旧 ipscan.json 文件名不被使用。
	writeIPCache(dir, []string{"172.64.146.10"})
	if got := readIPCache(dir); len(got) != 1 || got[0] != "172.64.146.10" {
		t.Fatalf("seeded cache round trip failed: %v", got)
	}
	if filepath.Base(ipCachePath(dir)) == "ipscan.json" {
		t.Fatal("cache filename must carry seed version so legacy ipscan.json is never read")
	}
}
