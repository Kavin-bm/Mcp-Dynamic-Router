//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunChecksAccessBeforeStartingServers(t *testing.T) {
	t.Setenv("ROUTERD_TOKEN", "")
	dir := t.TempDir()
	config, marker := filepath.Join(dir, "mcp.toml"), filepath.Join(dir, "started")
	if err := os.WriteFile(config, fmt.Appendf(nil, "[[servers]]\nname = \"s\"\ntransport = \"stdio\"\ncommand = \"touch\"\nargs = [%q]\n", marker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run("0.0.0.0:0", config, "", "", "", "", false); err == nil || !strings.Contains(err.Error(), "ROUTERD_TOKEN") {
		t.Fatalf("expected the missing token to be refused, got %v", err)
	}
	if err := run("127.0.0.1:0", config, "", "", "", "not an origin", false); err == nil || !strings.Contains(err.Error(), "allowed origin") {
		t.Fatalf("expected the origin to be refused, got %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("an MCP server was started first")
	}
}

func TestSignalEndsRunDespiteStuckCall(t *testing.T) {
	t.Setenv("ROUTERD_TOKEN", "")
	called, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "s", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "stuck", "description": "never ends", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			close(called)
			<-release
			return
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer server.Close()
	defer close(release)

	config := filepath.Join(t.TempDir(), "mcp.toml")
	if err := os.WriteFile(config, fmt.Appendf(nil, "[[servers]]\nname = \"s\"\nurl = %q\n", server.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	ended := make(chan error, 1)
	go func() { ended <- run(address, config, "", "", "", "", false) }()
	go func() {
		for range 100 {
			if response, err := http.Post("http://"+address+"/v1/execute", "application/json", strings.NewReader(`{"tool_id":"s.stuck","arguments":{}}`)); err == nil {
				_ = response.Body.Close()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-called:
	case err := <-ended:
		t.Fatalf("run ended early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("the tool was never called")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("run did not end after SIGTERM")
	}
}
