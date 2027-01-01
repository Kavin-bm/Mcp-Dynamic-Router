package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kavin-bm/mcp-dynamic-router/router"
)

const (
	stdioServerEnv = "ROUTER_TEST_STDIO_SERVER"
	badProtoEnv    = "ROUTER_TEST_BAD_PROTO"
	pidFileEnv     = "ROUTER_TEST_PID_FILE"
	stubbornEnv    = "ROUTER_TEST_STUBBORN" // pid file of a server that ignores a closed stdin
)

// The tests start this test binary again as their stdio MCP server.
func TestMain(m *testing.M) {
	if os.Getenv(badProtoEnv) != "" {
		if pidPath := os.Getenv(pidFileEnv); pidPath != "" {
			_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		reader := bufio.NewReader(os.Stdin)
		if line, err := reader.ReadBytes('\n'); err == nil {
			var req struct {
				ID any `json:"id"`
			}
			_ = json.Unmarshal(line, &req)
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "1999-01-01",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "bad-proto", "version": "1"},
				},
			})
			_, _ = os.Stdout.Write(append(resp, '\n'))
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	if os.Getenv(stdioServerEnv) == "" {
		// With -race a process waits a second before it exits, which is as long as
		// Close waits before it sends SIGTERM.
		_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
		os.Exit(m.Run())
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "ping", Description: "Answer with pong"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
	})
	if pidPath := os.Getenv(stubbornEnv); pidPath != "" {
		terminated := make(chan os.Signal, 1)
		signal.Notify(terminated, syscall.SIGTERM)
		_ = os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600)
		go func() {
			<-terminated
			_ = os.WriteFile(pidPath+".terminated", nil, 0o600)
			os.Exit(0)
		}()
		_ = server.Run(context.Background(), &mcp.StdioTransport{})
		time.Sleep(30 * time.Second) // stdin is closed, which this server ignores
		os.Exit(0)
	}
	_ = server.Run(context.Background(), &mcp.StdioTransport{})
}

func TestStdioServerOutlivesTheConnectContext(t *testing.T) {
	registry := router.NewRegistry()
	client := New(registry, nil)
	// routerd connects with a start-up timeout and cancels it once it is running.
	connecting, connected := context.WithTimeout(context.Background(), 10*time.Second)
	err := client.Connect(connecting, Server{Name: "echo", Transport: "stdio", Command: os.Args[0], Env: map[string]string{stdioServerEnv: "1"}})
	connected()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // long enough for a cancelled process to be gone

	tool, found := registry.Lookup("echo.ping")
	if !found {
		t.Fatal("echo.ping was not registered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.Call(ctx, tool, nil)
	if err != nil {
		t.Fatalf("the server should still be running: %v", err)
	}
	if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != "pong" {
		t.Fatalf("unexpected answer: %+v", result.Content)
	}
	if err := client.Close(); err != nil { // waits for the process to exit
		t.Fatalf("close: %v", err)
	}
}

func TestReloadDropsToolsOfServersNoLongerConfigured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.toml")
	edits := 0
	configure := func(servers ...string) {
		t.Helper()
		config := ""
		for _, name := range servers {
			config += fmt.Sprintf("[[servers]]\nname = %q\ntransport = \"stdio\"\ncommand = %q\n[servers.env]\n%s = \"1\"\n\n", name, os.Args[0], stdioServerEnv)
		}
		if len(servers) == 0 {
			config = "[[servers]]\nname = \"gone\"\ntransport = \"stdio\"\ncommand = \"/nonexistent/server\"\n"
		}
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		edits++
		later := time.Now().Add(time.Duration(edits) * time.Minute)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
	}
	registry := router.NewRegistry()
	refreshed := 0
	client := New(registry, func(context.Context) error { refreshed++; return nil })
	defer client.Close()
	client.configPath = path
	reload := func() []router.Tool {
		t.Helper()
		before := refreshed
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		client.checkConfigChanges(ctx)
		if refreshed == before {
			t.Fatal("the routing index was not rebuilt")
		}
		return registry.Snapshot().Tools
	}

	configure("one", "two")
	if tools := reload(); len(tools) != 2 {
		t.Fatalf("setup: %+v", tools)
	}
	configure("one")
	if tools := reload(); len(tools) != 1 || tools[0].ID != "one.ping" {
		t.Fatalf("only one.ping should be left, got %+v", tools)
	}
	configure()
	if tools := reload(); len(tools) != 0 {
		t.Fatalf("no server is connected, got %+v", tools)
	}
}

func TestStdioConnectUnsupportedProtocolKillsChildProcess(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "child.pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(string(data)); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	registry := router.NewRegistry()
	client := New(registry, nil)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := client.Connect(ctx, Server{
		Name:      "bad-proto",
		Transport: "stdio",
		Command:   os.Args[0],
		Env: map[string]string{
			badProtoEnv: "1",
			pidFileEnv:  pidPath,
		},
	})
	if err == nil {
		t.Fatal("expected Connect to fail on unsupported protocol version")
	}

	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("child did not start or write pid file: %v", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatalf("invalid pid %q: %v", string(data), err)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child process %d leaked after failed Connect", pid)
}

// Wrappers put a process between routerd and the server, as npx and scripts do.
var wrappers = map[string][]string{
	"direct":                nil,
	"wrapper":               {"sh", "-c", `"$0"; exit`},
	"wrapper that forwards": {"sh", "-c", `exec 3<&0; "$0" <&3 & c=$!; exec 3<&-; trap 'kill $c; wait $c; exit' TERM; wait $c`},
}

func wrapped(wrapper []string, env map[string]string) Server {
	command := append(append([]string(nil), wrapper...), os.Args[0])
	return Server{Name: "wrapped", Transport: "stdio", Command: command[0], Args: command[1:], Env: env}
}

func requireStopped(t *testing.T, pidPath string) {
	t.Helper()
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	for range 25 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("server process %d is still running", pid)
}

func TestCloseTerminatesServerThatIgnoresClosedStdin(t *testing.T) {
	for name, wrapper := range wrappers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pidPath := filepath.Join(t.TempDir(), "pid")
			client := New(router.NewRegistry(), nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.Connect(ctx, wrapped(wrapper, map[string]string{stdioServerEnv: "1", stubbornEnv: pidPath})); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			_ = client.Close()
			if took := time.Since(started); took > 4*time.Second {
				t.Errorf("Close took %s", took)
			}
			requireStopped(t, pidPath)
			if _, err := os.Stat(pidPath + ".terminated"); err != nil {
				t.Error("the server was killed without a SIGTERM first")
			}
		})
	}
}

func TestFailedConnectStopsWrappedServer(t *testing.T) {
	for name, wrapper := range wrappers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pidPath := filepath.Join(t.TempDir(), "pid")
			client := New(router.NewRegistry(), nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.Connect(ctx, wrapped(wrapper, map[string]string{badProtoEnv: "1", pidFileEnv: pidPath})); err == nil {
				t.Fatal("expected the protocol version to be refused")
			}
			requireStopped(t, pidPath)
		})
	}
}
