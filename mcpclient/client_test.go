package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kavin-bm/mcp-dynamic-router/router"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Result  any            `json:"result,omitempty"`
	Error   map[string]any `json:"error,omitempty"`
}

func writeRPC(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func defaultInitResult(name string) map[string]any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": name, "version": "1.0.0"},
	}
}

func TestReloadHasDeadlineWhenServerHangs(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("good"))
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusNoContent)
		case "tools/list":
			writeRPC(w, req.ID, map[string]any{
				"tools": []map[string]any{{"name": "ping", "description": "ping", "inputSchema": map[string]any{"type": "object"}}},
			})
		}
	}))
	defer good.Close()

	stuckRelease := make(chan struct{})
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			select {
			case <-r.Context().Done():
			case <-stuckRelease:
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer stuck.Close()
	defer close(stuckRelease)

	path := filepath.Join(t.TempDir(), "mcp.toml")
	writeConfig := func(url string, mtime time.Time) {
		t.Helper()
		cfg := fmt.Sprintf("[[servers]]\nname = \"srv\"\nurl = %q\ntransport = \"streamable-http\"\n", url)
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	registry := router.NewRegistry()
	var refreshes atomic.Int32
	client := New(registry, func(context.Context) error {
		refreshes.Add(1)
		return nil
	})
	client.reloadTimeout = 150 * time.Millisecond
	defer client.Close()

	base := time.Now()
	writeConfig(good.URL, base)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := client.connectServers(ctx, path); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	client.configPath = path
	client.lastModTime = base

	// Replace with a hanging server and trigger checkConfigChanges.
	writeConfig(stuck.URL, base.Add(time.Minute))
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.checkConfigChanges(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("checkConfigChanges blocked indefinitely on hanging server")
	}

	if tools := registry.Snapshot().Tools; len(tools) != 0 {
		t.Fatalf("expected old tools to be removed after timed-out reload, got %+v", tools)
	}

	// Correcting the config afterwards must still reload cleanly.
	writeConfig(good.URL, base.Add(2*time.Minute))
	client.checkConfigChanges(ctx)
	if tools := registry.Snapshot().Tools; len(tools) != 1 || tools[0].ID != "srv.ping" {
		t.Fatalf("expected recovered tool after fixing config, got %+v", tools)
	}
}

func TestReloadIgnoresInFlightToolListRefresh(t *testing.T) {
	var listCalls atomic.Int32
	list2Started := make(chan struct{})
	var list2Once sync.Once

	alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("alpha"))
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusNoContent)
		case "tools/list":
			if listCalls.Add(1) >= 2 {
				list2Once.Do(func() { close(list2Started) })
				time.Sleep(100 * time.Millisecond)
			}
			writeRPC(w, req.ID, map[string]any{
				"tools": []map[string]any{{"name": "ping", "description": "ping", "inputSchema": map[string]any{"type": "object"}}},
			})
		}
	}))
	defer alpha.Close()

	beta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("beta"))
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusNoContent)
		case "tools/list":
			writeRPC(w, req.ID, map[string]any{
				"tools": []map[string]any{{"name": "pong", "description": "pong", "inputSchema": map[string]any{"type": "object"}}},
			})
		}
	}))
	defer beta.Close()

	path := filepath.Join(t.TempDir(), "mcp.toml")
	base := time.Now()
	writeCfg := func(name, url string, mtime time.Time) {
		t.Helper()
		cfg := fmt.Sprintf("[[servers]]\nname = %q\nurl = %q\ntransport = \"streamable-http\"\n", name, url)
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	writeCfg("alpha", alpha.URL, base)
	registry := router.NewRegistry()
	client := New(registry, nil)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := client.connectServers(ctx, path); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	client.configPath = path
	client.lastModTime = base

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- client.SyncServer(context.Background(), "alpha")
	}()
	<-list2Started

	writeCfg("beta", beta.URL, base.Add(time.Minute))
	client.checkConfigChanges(ctx)
	<-syncDone

	for _, tool := range registry.Snapshot().Tools {
		if tool.Server == "alpha" {
			t.Fatalf("removed server tool %s was restored by in-flight SyncServer", tool.ID)
		}
	}
}

func TestCloseSessionsDoesNotBlockConnectedServers(t *testing.T) {
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			closeOnce.Do(func() { close(closeStarted) })
			<-releaseClose
			w.WriteHeader(http.StatusOK)
			return
		}
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("slow-close"))
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusNoContent)
		case "tools/list":
			writeRPC(w, req.ID, map[string]any{"tools": []any{}})
		}
	}))
	defer srv.Close()

	registry := router.NewRegistry()
	client := New(registry, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Connect(ctx, Server{Name: "slow-close", URL: srv.URL, Transport: "streamable-http"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	closedDone := make(chan error, 1)
	go func() {
		closedDone <- client.Close()
	}()

	<-closeStarted

	gotServers := make(chan []string, 1)
	go func() {
		gotServers <- client.ConnectedServers()
	}()

	select {
	case servers := <-gotServers:
		if len(servers) != 0 {
			close(releaseClose)
			t.Fatalf("expected empty ConnectedServers during close, got %v", servers)
		}
	case <-time.After(300 * time.Millisecond):
		close(releaseClose)
		<-closedDone
		t.Fatal("ConnectedServers blocked while sessions were closing")
	}

	close(releaseClose)
	if err := <-closedDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestConcurrentCallsAndShutdownWithStuckCall(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("tools"))
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusNoContent)
		case "tools/list":
			writeRPC(w, req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "slow", "description": "slow tool", "inputSchema": map[string]any{"type": "object"}},
					{"name": "fast", "description": "fast tool", "inputSchema": map[string]any{"type": "object"}},
				},
			})
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if params.Name == "slow" {
				slowOnce.Do(func() { close(slowStarted) })
				select {
				case <-releaseSlow:
				case <-r.Context().Done():
				}
			}
			writeRPC(w, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": params.Name + "-ok"}},
			})
		}
	}))
	defer srv.Close()
	defer close(releaseSlow)

	registry := router.NewRegistry()
	client := New(registry, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Connect(ctx, Server{Name: "srv", URL: srv.URL, Transport: "streamable-http"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	slowTool, ok := registry.Lookup("srv.slow")
	if !ok {
		t.Fatal("missing srv.slow")
	}
	fastTool, ok := registry.Lookup("srv.fast")
	if !ok {
		t.Fatal("missing srv.fast")
	}

	slowErr := make(chan error, 1)
	go func() {
		_, err := client.Call(context.Background(), slowTool, nil)
		slowErr <- err
	}()
	<-slowStarted

	// 1. A stuck call must not block another call to the same server.
	fastCtx, fastCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer fastCancel()
	type fastCallResult struct {
		res *mcp.CallToolResult
		err error
	}
	fastDone := make(chan fastCallResult, 1)
	go func() {
		res, err := client.Call(fastCtx, fastTool, nil)
		fastDone <- fastCallResult{res: res, err: err}
	}()
	var fastRes *mcp.CallToolResult
	select {
	case out := <-fastDone:
		if out.err != nil {
			t.Fatalf("fast call failed while slow call was in flight: %v", out.err)
		}
		fastRes = out.res
	case <-time.After(1 * time.Second):
		t.Fatal("fast call blocked while slow call was in flight")
	}
	if text, ok := fastRes.Content[0].(*mcp.TextContent); !ok || text.Text != "fast-ok" {
		t.Fatalf("unexpected fast result: %+v", fastRes.Content)
	}

	// 2. Shutdown must not wait for the stuck call.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Close blocked waiting for stuck Call")
	}

	select {
	case err := <-slowErr:
		if err == nil {
			t.Fatal("expected stuck Call to fail on Close")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("stuck Call goroutine did not exit after Close")
	}
}

func TestMockServersAnswerPing(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mock-servers")
	build := exec.Command("go", "build", "-o", bin, "../cmd/mock-servers")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build mock-servers: %v\n%s", err, out)
	}

	cmd := exec.Command(bin, "-weather", "127.0.0.1:0", "-calculator", "127.0.0.1:0")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mock-servers: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// The servers listen before they write this file, which names their ports.
	// The limits are for a busy computer; normally this takes milliseconds.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	config, err := LoadConfig(filepath.Join(dir, "mcp-mock.toml"))
	for err != nil || len(config.Servers) != 2 {
		if ctx.Err() != nil {
			t.Fatalf("mock-servers did not start: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
		config, err = LoadConfig(filepath.Join(dir, "mcp-mock.toml"))
	}

	for _, server := range config.Servers {
		c := mcp.NewClient(&mcp.Implementation{Name: "ping-test", Version: "1"}, nil)
		sess, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL}, nil)
		if err != nil {
			t.Fatalf("connect %s: %v", server.URL, err)
		}
		err = sess.Ping(ctx, nil)
		_ = sess.Close()
		if err != nil {
			t.Fatalf("ping %s failed: %v", server.URL, err)
		}
	}
}
