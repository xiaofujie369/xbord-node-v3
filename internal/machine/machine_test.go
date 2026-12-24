package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A node whose first start fails (e.g. a mistyped port) must start on a later
// discovery once the panel is corrected, without restarting the service.
func TestFailedNodeIsRetriedAfterPanelFix(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	goodPort := l.Addr().(*net.TCPAddr).Port
	l.Close()

	var port atomic.Int64
	port.Store(350000)
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any = map[string]any{"data": true}
		switch {
		case strings.HasSuffix(r.URL.Path, "/machine/nodes"):
			body = map[string]any{"nodes": []map[string]any{{"id": 7, "type": "shadowsocks", "name": "test"}}}
		case strings.HasSuffix(r.URL.Path, "/handshake"):
			body = map[string]any{"websocket": map[string]any{"enabled": false}}
		case strings.HasSuffix(r.URL.Path, "/config"):
			body = map[string]any{"protocol": "shadowsocks", "listen_ip": "127.0.0.1", "server_port": port.Load(), "cipher": "aes-128-gcm"}
		case strings.HasSuffix(r.URL.Path, "/user"):
			body = map[string]any{"users": []map[string]any{{"id": 1, "uuid": "11111111-1111-4111-8111-111111111111"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(body)
	}))
	defer panel.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	yml := fmt.Sprintf("panel: {url: %q}\nmachine: {machine_id: 1, token: test-token}\nkernel: {type: singbox, config_dir: %q}\n", panel.URL, dir)
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	o := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handle := func() *nodeHandle {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.nodes[7]
	}
	listening := func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", goodPort), time.Second)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}

	o.rediscover(ctx)
	waitFor(t, "the failed node to be released", func() bool { return handle() == nil })

	port.Store(int64(goodPort))
	o.rediscover(ctx)
	waitFor(t, "the corrected node to listen", listening)

	// Further discoveries must leave a running node alone.
	running := handle()
	o.rediscover(ctx)
	if running == nil || handle() != running {
		t.Fatal("a running node was restarted by discovery")
	}

	o.stopNode(7)
	if handle() != nil || listening() {
		t.Fatal("node still present after stop")
	}
}
