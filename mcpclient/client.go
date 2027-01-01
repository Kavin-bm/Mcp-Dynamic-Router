package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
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
	defaultHTTPLimit     = 5 * time.Second
	// A stdio server gets this long to exit after its stdin closes, again after
	// SIGTERM, and again after SIGKILL.
	closeStepTimeout = time.Second
)

type session struct {
	mu        sync.Mutex
	session   *mcp.ClientSession
	conn      mcp.Connection
	stopGroup func() // stops what a stdio server leaves behind; runs once
	ctx       context.Context
	cancel    context.CancelFunc
}

// openTransport remembers its connection. The SDK does not close it when a
// server answers with an unsupported protocol version.
type openTransport struct {
	mcp.Transport
	conn mcp.Connection
}

func (t *openTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	t.conn = conn
	return conn, err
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
	reloadTimeout      time.Duration      // Limit for connecting all servers, and again for rebuilding the index
	httpLimit          time.Duration      // Limit for HTTP requests that are not calls, see limitedTransport
	clientName         string             // Name sent in mcp.ClientOptions
	clientVersion      string             // Version sent in mcp.ClientOptions
}

func New(registry *router.Registry, onToolsChanged func(context.Context) error, options ...Option) *Client {
	client := &Client{registry: registry, onToolsChanged: onToolsChanged, sessions: make(map[string]*session), reloadTimeout: defaultReloadTimeout, httpLimit: defaultHTTPLimit, clientName: "mcp-dynamic-router", clientVersion: "0.1.0"}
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
	connectCtx, cancel := context.WithTimeout(ctx, c.reloadTimeout)
	defer cancel()
	results := make(chan connectResult, len(config.Servers))
	var wait sync.WaitGroup
	for _, server := range config.Servers {
		wait.Add(1)
		go func(server Server) {
			defer wait.Done()
			results <- connectResult{name: server.Name, err: c.Connect(connectCtx, server)}
		}(server)
	}
	wait.Wait()
	close(results)
	for result := range results {
		if result.err != nil {
			report.Failed[result.name] = result.err.Error()
			if _, err := c.get(result.name); err != nil {
				c.registry.RemoveServer(result.name) // tools from before a reload
			}
		} else {
			report.Connected = append(report.Connected, result.name)
		}
	}
	sort.Strings(report.Connected)
	err := c.rebuildIndex(ctx)
	if len(report.Connected) == 0 {
		return report, fmt.Errorf("could not connect any configured MCP server")
	}
	if err != nil {
		return report, fmt.Errorf("build routing index: %w", err)
	}
	return report, nil
}

// rebuildIndex has a time limit of its own: the time that connecting took must
// not leave the embedder without any.
func (c *Client) rebuildIndex(ctx context.Context) error {
	if c.onToolsChanged == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.reloadTimeout)
	defer cancel()
	return c.onToolsChanged(ctx)
}

// Connect starts a session with server and registers its tools. It returns when
// ctx ends; for a stdio server only after its process has been stopped.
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
		ownGroup(cmd)
		transport = &mcp.CommandTransport{Command: cmd, TerminateDuration: closeStepTimeout}
	case "streamable-http", "http":
		if server.URL == "" {
			return fmt.Errorf("server %q (%s) requires url", server.Name, server.Transport)
		}
		transport = &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: limitClient(server.HTTPClient, c.httpLimit)}
	default:
		return fmt.Errorf("server %q uses unsupported transport %q; use streamable-http or stdio", server.Name, server.Transport)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: c.clientName, Version: c.clientVersion}, &mcp.ClientOptions{
		KeepAlive:          30 * time.Second,
		ElicitationHandler: c.resolveElicitation(server.Name),
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			go c.refreshAfterNotification(server.Name)
		},
	})
	opened := &openTransport{Transport: transport}
	connect := func() (*mcp.ClientSession, error) {
		connected, err := client.Connect(ctx, opened, nil)
		if err != nil && opened.conn != nil {
			_ = opened.conn.Close()
		}
		return connected, err
	}
	var connected *mcp.ClientSession
	var err error
	if cmd != nil {
		// Waiting is safe, every step of stopping a process has a limit.
		if connected, err = connect(); err != nil {
			stopGroup(cmd)
		}
	} else {
		connected, err = await(ctx, connect, func(late *mcp.ClientSession) { _ = late.Close() })
	}
	if err != nil {
		return fmt.Errorf("connect %s: %w", server.Name, err)
	}
	holder := &session{session: connected, conn: opened.conn, stopGroup: func() {}}
	holder.ctx, holder.cancel = context.WithCancel(context.Background())
	if cmd != nil {
		holder.stopGroup = sync.OnceFunc(func() { stopGroup(cmd) })
		go func() { // a server that ends by itself
			_ = connected.Wait()
			holder.stopGroup()
		}()
	}

	c.mu.Lock()
	previous := c.sessions[server.Name]
	c.sessions[server.Name] = holder
	c.mu.Unlock()
	if previous != nil {
		_ = closeSession(previous)
	}
	if err := c.SyncServer(ctx, server.Name); err != nil {
		c.mu.Lock()
		if c.sessions[server.Name] == holder {
			delete(c.sessions, server.Name)
		}
		c.mu.Unlock()
		_ = closeSession(holder)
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
	response, err := await(syncCtx, func() (*mcp.ListToolsResult, error) {
		return holder.session.ListTools(syncCtx, &mcp.ListToolsParams{})
	}, nil)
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
	result, err := await(callCtx, func() (*mcp.CallToolResult, error) {
		return holder.session.CallTool(callCtx, &mcp.CallToolParams{Name: tool.Name, Arguments: arguments})
	}, nil)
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
	// Close sessions while the watcher stops: each can take a few seconds. A
	// second pass gets any session that a running reload still added.
	_, err := c.closeSessions()
	c.watcherWait.Wait()
	_, lateErr := c.closeSessions()
	return errors.Join(err, lateErr)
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
			if err := closeSession(holder); err != nil {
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

// closeSession takes at most about 3.5 seconds: the SDK's own steps for stopping
// a process plus stopGroup, or the limit on the HTTP DELETE.
func closeSession(holder *session) error {
	holder.cancel()
	// Stops the keepalive. It can wait for a running elicitation handler or a
	// blocked write, so closing the connection itself does not wait for it.
	go func() { _ = holder.session.Close() }()
	err := holder.conn.Close()
	holder.stopGroup()
	return err
}

// await returns when do does, or when ctx ends. The SDK can outlast ctx, since
// it tells the server about the cancellation first. A result that comes too
// late goes to discard.
func await[T any](ctx context.Context, do func() (T, error), discard func(T)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := do()
		done <- outcome{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		if discard != nil {
			go func() {
				if result := <-done; result.err == nil {
					discard(result.value)
				}
			}()
		}
		var none T
		return none, ctx.Err()
	}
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
	closed, _ := c.closeSessions()
	// Remove old tools after sessions have stopped so in-flight notifications
	// cannot re-register tools for disconnected servers. Tools of servers that
	// stay configured are kept while those reconnect.
	configured := make(map[string]bool, len(newConfig.Servers))
	for _, server := range newConfig.Servers {
		configured[server.Name] = true
	}
	dropped := false
	for _, name := range closed {
		if !configured[name] {
			c.registry.RemoveServer(name)
			dropped = true
		}
	}
	if dropped {
		if err := c.rebuildIndex(ctx); err != nil {
			log.Printf("[MCP Watcher] Could not rebuild the routing index: %v", err)
		}
	}
	// Use connectConfig instead of connectServers to avoid re-parsing the validated config
	if report, err := c.connectConfig(ctx, newConfig); err != nil {
		log.Printf("[MCP Watcher] Reload failed for config %s: %v %v", path, err, report.Failed)
	} else {
		log.Printf("[MCP Watcher] Reload done. connected=%v failed=%v", report.Connected, report.Failed)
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
