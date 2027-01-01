package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"sync"
	"time"

	"github.com/kavin-bm/mcp-dynamic-router/router"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Server struct {
	Name       string            `toml:"name"`
	URL        string            `toml:"url,omitempty"`
	Transport  string            `toml:"transport"`
	Command    string            `toml:"command,omitempty"`
	Args       []string          `toml:"args,omitempty"`
	Env        map[string]string `toml:"env,omitempty"`
	HTTPClient *http.Client      `toml:"-"`
}

type ElicitationHandler func(context.Context, string, *mcp.ElicitRequest) (*mcp.ElicitResult, error)

type Option func(*Client)

func WithElicitationHandler(handler ElicitationHandler) Option {
	return func(client *Client) { client.elicitationHandler = handler }
}

func WithClientInfo(name, version string) Option {
	return func(client *Client) {
		client.clientName = name
		client.clientVersion = version
	}
}

type ConnectReport struct {
	Connected []string          `json:"connected"`
	Failed    map[string]string `json:"failed,omitempty"`
}

const (
	defaultReloadTimeout = 30 * time.Second
	defaultCloseTimeout  = 2 * time.Second
)

type session struct {
	mu      sync.Mutex
	server  Server
	session *mcp.ClientSession
	cmd     *exec.Cmd
	ctx     context.Context
	cancel  context.CancelFunc
}

// Client manages active connections to MCP servers, mirrors their tools to the
// registry, and watches the config file for hot-reloads.
type Client struct {
	registry           *router.Registry
	onToolsChanged     func(context.Context) error
	mu                 sync.RWMutex
	sessions           map[string]*session
	elicitation        ElicitationConfig
	elicitationHandler ElicitationHandler
	configPath         string             // Path to the mcp.toml file
	lastModTime        time.Time          // Last recorded modification time of the config
	watcherCancel      context.CancelFunc // Cancels the background file watcher goroutine
	watcherWait        sync.WaitGroup     // Coordinates watcher shutdown
	onReload           func()             // Test hook called after checkConfigChanges reloads config
	reloadTimeout      time.Duration      // Override for reload deadline (defaults to defaultReloadTimeout)
	closeTimeout       time.Duration      // Override for session close deadline (defaults to defaultCloseTimeout)
	clientName         string             // Name sent in mcp.ClientOptions
	clientVersion      string             // Version sent in mcp.ClientOptions
}

func New(registry *router.Registry, onToolsChanged func(context.Context) error, options ...Option) *Client {
	client := &Client{registry: registry, onToolsChanged: onToolsChanged, sessions: make(map[string]*session), clientName: "mcp-dynamic-router", clientVersion: "0.1.0"}
	for _, option := range options {
		option(client)
	}
	return client
}

// ConnectFile loads mcp.toml, connects every configured server, and starts the
// background config-file watcher. Individual server failures are returned in the
// report so healthy servers remain usable. The watcher is always started so that
// a corrected config is picked up automatically even if the initial connect fails.
func (c *Client) ConnectFile(ctx context.Context, configPath string) (ConnectReport, error) {
	report, err := c.connectServers(ctx, configPath)
	c.startWatcher(configPath)
	return report, err
}


// connectServers loads the config file, dials every server, and calls
// onToolsChanged. It intentionally does NOT start or restart the watcher —
// callers that are already inside the watcher goroutine must use this method
// to avoid spawning a second concurrent watcher.
func (c *Client) connectServers(ctx context.Context, configPath string) (ConnectReport, error) {
	config, err := LoadConfig(configPath)
	if err != nil {
		return ConnectReport{}, err
	}
	return c.connectConfig(ctx, config)
}

func (c *Client) connectConfig(ctx context.Context, config FileConfig) (ConnectReport, error) {
	c.elicitation = config.Elicitation
	report := ConnectReport{Failed: make(map[string]string)}
	type connectResult struct {
		name string
		err  error
	}
	results := make(chan connectResult, len(config.Servers))
	var wait sync.WaitGroup
	for _, server := range config.Servers {
		wait.Add(1)
		go func(server Server) {
			defer wait.Done()
			results <- connectResult{name: server.Name, err: c.Connect(ctx, server)}
		}(server)
	}
	wait.Wait()
	close(results)
	for result := range results {
		if result.err != nil {
			report.Failed[result.name] = result.err.Error()
		} else {
			report.Connected = append(report.Connected, result.name)
		}
	}
	sort.Strings(report.Connected)
	if len(report.Connected) == 0 {
		return report, fmt.Errorf("could not connect any configured MCP server")
	}
	if c.onToolsChanged != nil {
		if err := c.onToolsChanged(ctx); err != nil {
			return report, fmt.Errorf("build routing index: %w", err)
		}
	}
	return report, nil
}

func (c *Client) Connect(ctx context.Context, server Server) error {
	if server.Name == "" {
		return fmt.Errorf("server name is required")
	}
	if server.Transport == "" {
		server.Transport = "streamable-http"
	}
	var cmd *exec.Cmd
	var transport mcp.Transport
	switch server.Transport {
	case "stdio":
		if server.Command == "" {
			return fmt.Errorf("server %q uses stdio transport but command is empty", server.Name)
		}
		// Not CommandContext: ctx only covers connecting, and ending it would kill
		// the server. Closing the session stops the process.
		cmd = exec.Command(server.Command, server.Args...)
		if len(server.Env) > 0 {
			cmd.Env = append([]string(nil), os.Environ()...)
			for k, v := range server.Env {
				cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
			}
		}
		transport = &mcp.CommandTransport{Command: cmd}
	case "streamable-http", "http":
		if server.URL == "" {
			return fmt.Errorf("server %q (%s) requires url", server.Name, server.Transport)
		}
		transport = &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: server.HTTPClient}
	default:
		return fmt.Errorf("server %q uses unsupported transport %q; use streamable-http or stdio", server.Name, server.Transport)
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	holder := &session{server: server, cmd: cmd, ctx: sessionCtx, cancel: sessionCancel}
	client := mcp.NewClient(&mcp.Implementation{Name: c.clientName, Version: c.clientVersion}, &mcp.ClientOptions{
		KeepAlive:          30 * time.Second,
		ElicitationHandler: c.resolveElicitation(server.Name),
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			go c.refreshAfterNotification(server.Name)
		},
	})
	connected, err := client.Connect(ctx, transport, nil)
	if err != nil {
		sessionCancel()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		return fmt.Errorf("connect %s: %w", server.Name, err)
	}
	holder.session = connected

	c.mu.Lock()
	previous := c.sessions[server.Name]
	c.sessions[server.Name] = holder
	c.mu.Unlock()
	if previous != nil {
		_ = c.closeSession(previous)
	}
	if err := c.SyncServer(ctx, server.Name); err != nil {
		c.mu.Lock()
		if c.sessions[server.Name] == holder {
			delete(c.sessions, server.Name)
		}
		c.mu.Unlock()
		_ = c.closeSession(holder)
		return err
	}
	return nil
}

func (c *Client) SyncServer(ctx context.Context, serverName string) error {
	holder, err := c.get(serverName)
	if err != nil {
		return err
	}
	holder.mu.Lock()
	defer holder.mu.Unlock()
	syncCtx, cancel := withSessionContext(ctx, holder.ctx)
	defer cancel()
	response, err := holder.session.ListTools(syncCtx, &mcp.ListToolsParams{})
	if err != nil {
		return fmt.Errorf("list tools from %s: %w", serverName, err)
	}
	tools := make([]router.Tool, 0, len(response.Tools))
	for _, source := range response.Tools {
		schema, err := json.Marshal(source.InputSchema)
		if err != nil {
			return fmt.Errorf("marshal schema for %s.%s: %w", serverName, source.Name, err)
		}
		readOnly := source.Annotations != nil && source.Annotations.ReadOnlyHint
		tools = append(tools, router.Tool{Server: serverName, Name: source.Name, Description: source.Description, InputSchema: schema, ReadOnly: readOnly})
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.sessions[serverName] != holder {
		return fmt.Errorf("MCP server %q is not connected", serverName)
	}
	return c.registry.ReplaceServer(serverName, tools)
}

func (c *Client) resolveElicitation(serverName string) func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	if !c.elicitation.Enabled {
		return nil
	}
	return func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		timeoutCtx, cancel := context.WithTimeout(ctx, c.elicitation.Duration())
		defer cancel()
		if c.elicitationHandler != nil {
			return c.elicitationHandler(timeoutCtx, serverName, request)
		}
		if c.elicitation.AutoAccept {
			return &mcp.ElicitResult{Action: "accept"}, nil
		}
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
}

func (c *Client) Call(ctx context.Context, tool router.Tool, arguments map[string]any) (*mcp.CallToolResult, error) {
	holder, err := c.get(tool.Server)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withSessionContext(ctx, holder.ctx)
	defer cancel()
	result, err := holder.session.CallTool(callCtx, &mcp.CallToolParams{Name: tool.Name, Arguments: arguments})
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", tool.ID, err)
	}
	return result, nil
}

// Close terminates all active server connections, cancels the background config
// file watcher, and waits for its goroutine to safely exit.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.watcherCancel != nil {
		c.watcherCancel()
	}
	c.mu.Unlock()
	c.watcherWait.Wait()

	_, err := c.closeSessions()
	return err
}

// closeSessions closes active connections to all servers without stopping the config watcher.
func (c *Client) closeSessions() ([]string, error) {
	c.mu.Lock()
	sessions := c.sessions
	c.sessions = make(map[string]*session)
	c.mu.Unlock()

	names := make([]string, 0, len(sessions))
	for name := range sessions {
		names = append(names, name)
	}
	sort.Strings(names)

	var (
		errMu sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	for name, holder := range sessions {
		wg.Add(1)
		go func(name string, holder *session) {
			defer wg.Done()
			log.Printf("[MCP Client] Closing connection session for server %q", name)
			if err := c.closeSession(holder); err != nil {
				errMu.Lock()
				if first == nil {
					first = fmt.Errorf("close %s: %w", name, err)
				}
				errMu.Unlock()
			}
		}(name, holder)
	}
	wg.Wait()
	return names, first
}

func (c *Client) closeSession(holder *session) error {
	if holder == nil {
		return nil
	}
	if holder.cancel != nil {
		holder.cancel()
	}
	if holder.session == nil {
		return nil
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- holder.session.Close()
	}()
	timer := time.NewTimer(c.getCloseTimeout())
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		if holder.cmd != nil && holder.cmd.Process != nil {
			_ = holder.cmd.Process.Kill()
		}
		return fmt.Errorf("close session timed out")
	}
}

func (c *Client) getReloadTimeout() time.Duration {
	if c.reloadTimeout > 0 {
		return c.reloadTimeout
	}
	return defaultReloadTimeout
}

func (c *Client) getCloseTimeout() time.Duration {
	if c.closeTimeout > 0 {
		return c.closeTimeout
	}
	return defaultCloseTimeout
}

func withSessionContext(ctx, sessionCtx context.Context) (context.Context, context.CancelFunc) {
	if sessionCtx == nil {
		return context.WithCancel(ctx)
	}
	derived, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(sessionCtx, cancel)
	return derived, func() {
		stop()
		cancel()
	}
}

// startWatcher registers the config file path and starts a background polling ticker
// to detect configuration modifications and trigger hot-reloads.
func (c *Client) startWatcher(configPath string) {
	c.mu.Lock()
	if c.watcherCancel != nil {
		c.watcherCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.watcherCancel = cancel
	c.configPath = configPath
	if info, err := os.Stat(configPath); err == nil {
		c.lastModTime = info.ModTime()
	}
	c.mu.Unlock()

	c.watcherWait.Add(1)
	go func() {
		defer c.watcherWait.Done()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.checkConfigChanges(ctx)
			}
		}
	}()
}

// checkConfigChanges stats the configuration file, comparing its mod-time to our cached value.
// If changed, it shuts down all connections and triggers a full client reconnect.
func (c *Client) checkConfigChanges(ctx context.Context) {
	c.mu.Lock()
	path := c.configPath
	lastMod := c.lastModTime
	c.mu.Unlock()

	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return // Ignore stat errors (e.g. temporary write lock)
	}
	if !info.ModTime().After(lastMod) {
		return
	}

	// 1. Validate the modified config BEFORE terminating active connections!
	newConfig, err := LoadConfig(path)
	if err != nil {
		log.Printf("[MCP Watcher] Config file %s modified but invalid (%v); keeping existing connections", path, err)
		return
	}

	c.mu.Lock()
	c.lastModTime = info.ModTime()
	c.mu.Unlock()

	log.Printf("[MCP Watcher] Config file %s modified; performing hot-reload for %d servers...", path, len(newConfig.Servers))
	removedServers, _ := c.closeSessions()
	// Remove old tools after sessions have stopped so in-flight notifications
	// cannot re-register tools for disconnected servers.
	for _, name := range removedServers {
		c.registry.RemoveServer(name)
	}
	reloadTimeout := c.getReloadTimeout()
	reloadCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	// Use connectConfig instead of connectServers to avoid re-parsing the validated config
	_, reloadErr := c.connectConfig(reloadCtx, newConfig)
	if reloadErr != nil {
		log.Printf("[MCP Watcher] Reload failed for config %s: %v", path, reloadErr)
		// connectConfig only rebuilds the index when a server connects, or may
		// fail to rebuild if reloadCtx expired on another slow server.
		if c.onToolsChanged != nil && ctx.Err() == nil {
			indexCtx, indexCancel := context.WithTimeout(ctx, reloadTimeout)
			_ = c.onToolsChanged(indexCtx)
			indexCancel()
		}
	} else {
		log.Printf("[MCP Watcher] Reload succeeded. All connections refreshed.")
	}

	c.mu.Lock()
	onReloadHook := c.onReload
	c.mu.Unlock()
	if onReloadHook != nil {
		onReloadHook()
	}
}

func (c *Client) get(serverName string) (*session, error) {
	c.mu.RLock()
	holder := c.sessions[serverName]
	c.mu.RUnlock()
	if holder == nil {
		return nil, fmt.Errorf("MCP server %q is not connected", serverName)
	}
	return holder, nil
}

func (c *Client) ConnectedServers() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	servers := make([]string, 0, len(c.sessions))
	for name := range c.sessions {
		servers = append(servers, name)
	}
	sort.Strings(servers)
	return servers
}

func (c *Client) refreshAfterNotification(serverName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.SyncServer(ctx, serverName); err != nil {
		log.Printf("[MCP Client] Failed to sync server %q after tool list change: %v", serverName, err)
		return
	}
	if c.onToolsChanged != nil {
		if err := c.onToolsChanged(ctx); err != nil {
			log.Printf("[MCP Client] Failed to update tools after notification for %q: %v", serverName, err)
		}
	}
}
