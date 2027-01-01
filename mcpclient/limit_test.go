package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kavin-bm/mcp-dynamic-router/router"
)

// silentServer never answers the given HTTP methods or JSON-RPC methods; "*"
// means all of them. Its one tool "work" takes toolTime.
func silentServer(t *testing.T, toolTime time.Duration, silent ...string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if slices.Contains(silent, "*") || slices.Contains(silent, r.Method) || slices.Contains(silent, req.Method) {
			<-release
			return
		}
		switch req.Method {
		case "initialize":
			writeRPC(w, req.ID, defaultInitResult("silent"))
		case "tools/list":
			writeRPC(w, req.ID, map[string]any{"tools": []map[string]any{{"name": "work", "description": "work", "inputSchema": map[string]any{"type": "object"}}}})
		case "tools/call":
			time.Sleep(toolTime)
			writeRPC(w, req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "done"}}})
		case "":
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	return server
}

func configure(t *testing.T, client *Client, servers map[string]string) {
	t.Helper()
	config := ""
	for name, url := range servers {
		config += fmt.Sprintf("[[servers]]\nname = %q\nurl = %q\n\n", name, url)
	}
	if client.configPath == "" {
		client.configPath = filepath.Join(t.TempDir(), "mcp.toml")
		client.lastModTime = time.Now()
	}
	if err := os.WriteFile(client.configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	later := client.lastModTime.Add(time.Minute)
	if err := os.Chtimes(client.configPath, later, later); err != nil {
		t.Fatal(err)
	}
}

func within(t *testing.T, limit time.Duration, what string, do func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); do() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s took longer than %s", what, limit)
	}
}

func TestReloadEndsWhateverTheServerLeavesUnanswered(t *testing.T) {
	for name, silent := range map[string][]string{
		"everything":                {"*"},
		"list and its cancellation": {"tools/list", "notifications/cancelled"},
		"initialized":               {"notifications/initialized"},
		"close":                     {"tools/list", "DELETE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := New(router.NewRegistry(), nil)
			client.reloadTimeout, client.httpLimit = 300*time.Millisecond, 300*time.Millisecond
			configure(t, client, map[string]string{"silent": silentServer(t, 0, silent...).URL})
			within(t, 2*time.Second, "reload", func() { client.checkConfigChanges(context.Background()) })
			within(t, 2*time.Second, "Close", func() { _ = client.Close() })
		})
	}
}

func TestServerWithoutEventStreamStillWorks(t *testing.T) {
	registry := router.NewRegistry()
	client := New(registry, nil)
	client.httpLimit = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The tool takes longer than the limit, which must not apply to calls.
	if err := client.Connect(ctx, Server{Name: "s", URL: silentServer(t, 700*time.Millisecond, "GET").URL}); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tool, _ := registry.Lookup("s.work")
	if _, err := client.Call(ctx, tool, nil); err != nil {
		t.Fatalf("slow tool: %v", err)
	}
}

func TestCallEndsWithItsContext(t *testing.T) {
	registry := router.NewRegistry()
	client := New(registry, nil)
	server := silentServer(t, 0, "tools/call", "notifications/cancelled", "DELETE")
	if err := client.Connect(context.Background(), Server{Name: "s", URL: server.URL}); err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Lookup("s.work")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	within(t, time.Second, "Call", func() {
		if _, err := client.Call(ctx, tool, nil); err == nil {
			t.Error("expected an error")
		}
	})
	within(t, 3*time.Second, "Close", func() { _ = client.Close() })
}

func TestReloadRebuildsIndexWithTimeLeft(t *testing.T) {
	type rebuild struct {
		tools []string
		err   error
	}
	registry := router.NewRegistry()
	var rebuilds []rebuild
	client := New(registry, func(ctx context.Context) error {
		names := []string{}
		for _, tool := range registry.Snapshot().Tools {
			names = append(names, tool.ID)
		}
		rebuilds = append(rebuilds, rebuild{names, ctx.Err()})
		return nil
	})
	client.reloadTimeout = 300 * time.Millisecond
	defer client.Close()
	kept := silentServer(t, 0).URL
	configure(t, client, map[string]string{"kept": kept, "dropped": kept})
	client.checkConfigChanges(context.Background())
	rebuilds = nil

	configure(t, client, map[string]string{"kept": kept, "slow": silentServer(t, 0, "initialize").URL})
	client.checkConfigChanges(context.Background())
	// Once before waiting for the slow server, once after.
	if len(rebuilds) != 2 {
		t.Fatalf("expected 2 rebuilds, got %+v", rebuilds)
	}
	for _, got := range rebuilds {
		if got.err != nil || !slices.Equal(got.tools, []string{"kept.work"}) {
			t.Errorf("unexpected rebuild: %+v", got)
		}
	}
}
