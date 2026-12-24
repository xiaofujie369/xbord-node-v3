//go:build integration

package singbox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// A dead primary resolver must fall through to a working one for real traffic.
func TestFailoverEndToEnd(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	// 192.0.2.1 (TEST-NET) never answers.
	cfg := fmt.Sprintf(`{"log":{"level":"debug"},
	 "dns":{"servers":[{"type":"udp","tag":"dead","server":"192.0.2.1"},{"type":"udp","tag":"pub","server":"1.1.1.1"},
	   {"type":"failover","tag":"fo","servers":["dead","pub"],"timeout":"1s"}],"final":"fo","strategy":"ipv4_only"},
	 "inbounds":[{"type":"socks","tag":"in","listen":"127.0.0.1","listen_port":%d}],
	 "outbounds":[{"type":"direct","tag":"direct"}],
	 "route":{"default_domain_resolver":"fo","final":"direct"}}`, port)
	b, _, cancel, err := prepareRuntime([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	proxy, _ := url.Parse(fmt.Sprintf("socks5h://127.0.0.1:%d", port))
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 15 * time.Second}
	ctx, done := context.WithTimeout(context.Background(), 15*time.Second)
	defer done()
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://www.cloudflare.com/cdn-cgi/trace", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("request through proxy failed: %v", err)
	}
	resp.Body.Close()
	t.Logf("HTTP %d via failover DNS in %v", resp.StatusCode, time.Since(start))
}
