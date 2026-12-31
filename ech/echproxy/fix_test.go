package echproxy

import (
	"context"
	"encoding/base64"
	"net"
	"testing"
	"time"
)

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
	// 2026-12-31 晚间 live 值（与 cloudflare-dns.com 及 archiveofourown.org
	// 自身 HTTPS ech= 一致）；白天值 AEX+DQBBBw... 当晚已轮换失效。
	want := "AEX+DQBBCAAgACDiab1ed9Ns7/Ip398Qkxt9GXL1/9Ow+AxZBD7EhDqLNwAEAAEAAQASY2xvdWRmbGFyZS1lY2guY29tAAA="
	if builtinCFECHConfigB64 != want {
		t.Errorf("builtin snapshot outdated, got %s", builtinCFECHConfigB64)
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
