package echproxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 回归测试（2026-12-31 真机 malformed HTTP response）：
// 服务端 ALPN 协商到 h2 时，请求必须走 HTTP/2 而非被 HTTP/1.1 解析；
// 服务端只给 http/1.1 时，请求必须走 HTTP/1.1。两次都走 newHostTransport
// 的真实拨号链（uTLS Chrome ClientHello + wrapNegotiated），只把
// hostDialContext 换成直连本地 httptest 服务（沙箱回环可测，外部 TLS
// 结果不作电信证据）。

// dialVia 把 hc 的候选 IP 指向本地测试服务端口，并返回走真实拨号链的 transport。
// httptest 监听在随机端口，hostDialContext 从 addr 取端口，故请求 URL 必须
// 带测试端口；候选 IP 用 127.0.0.1。
func transportForTestServer(t *testing.T, srv *httptest.Server) (*hostTransport, string) {
	t.Helper()
	hc := &hostConf{ips: []string{"127.0.0.1"}, as13335: false}
	// 非 AS13335 路径走 plain TLS（无 ECH），与生产次级上游一致；
	// 协商结果同样经 wrapNegotiated 包装，覆盖 h2/http1.1 两种协商。
	ht := newHostTransport("example.com", hc, true)
	return ht, srv.URL
}

func doGet(t *testing.T, ht *hostTransport, rawurl string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	ctx := req.Context()
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := ht.RoundTrip(req.WithContext(ctx))
	if err != nil {
		t.Fatalf("round trip %s: %v", rawurl, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
	return string(body)
}

func TestHostTransportDispatchesH2(t *testing.T) {
	// EnableHTTP2 的 httptest 服务会协商 h2（ALPN 由服务端配置决定）。
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	ht, base := transportForTestServer(t, srv)
	body := doGet(t, ht, base+"/works")
	if !strings.Contains(body, "proto=HTTP/2.0") {
		t.Fatalf("expected HTTP/2.0 request, got body %q (proto recorded=%q)", body, ht.currentProto())
	}
	if got := ht.currentProto(); got != "h2" {
		t.Fatalf("recorded proto=%q want h2", got)
	}
	// 第二次请求应直接复用 h2 连接池。
	body = doGet(t, ht, base+"/invite_requests")
	if !strings.Contains(body, "proto=HTTP/2.0") {
		t.Fatalf("second request not HTTP/2: %q", body)
	}
}

func TestHostTransportDispatchesHTTP1(t *testing.T) {
	// 不启用 HTTP/2 的服务只协商 http/1.1：分发层先探 h2 失败后回退 h1。
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))
	// 不开 EnableHTTP2：服务端 ALPN 只给 http/1.1。
	tlsSrv.Config.TLSConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	ht, base := transportForTestServer(t, tlsSrv)
	body := doGet(t, ht, base+"/works")
	if !strings.Contains(body, "proto=HTTP/1.1") {
		t.Fatalf("expected HTTP/1.1 request, got body %q (proto recorded=%q)", body, ht.currentProto())
	}
	// 第二次请求应记住 http/1.1 结论直接走 h1。
	body = doGet(t, ht, base+"/invite_requests")
	if !strings.Contains(body, "proto=HTTP/1.1") {
		t.Fatalf("second request not HTTP/1.1: %q", body)
	}
}
