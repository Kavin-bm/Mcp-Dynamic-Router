package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	dynamicrouter "github.com/kavin-bm/mcp-dynamic-router"
	"github.com/kavin-bm/mcp-dynamic-router/embedding"
	"github.com/kavin-bm/mcp-dynamic-router/router"
	"github.com/kavin-bm/mcp-dynamic-router/selector"
	"github.com/kavin-bm/mcp-dynamic-router/streamrag"
	"github.com/kavin-bm/mcp-dynamic-router/telemetry"
)

var version = "dev"

type streamRequest struct {
	SessionID  string  `json:"session_id"`
	Transcript string  `json:"transcript"`
	Context    string  `json:"context,omitempty"`
	Final      bool    `json:"final"`
	Confidence float64 `json:"confidence,omitempty"`
}

type executeRequest struct {
	ToolID    string         `json:"tool_id"`
	Arguments map[string]any `json:"arguments"`
}

type streamEntry struct {
	session  *streamrag.Session
	lastSeen time.Time
}

type api struct {
	app       *dynamicrouter.App
	tracing   bool
	mu        sync.Mutex
	sessions  map[string]*streamEntry
	metricsMu sync.Mutex
	requests  map[string]int64
	decisions map[string]int64
}

func (a *api) recordRequest(endpoint string) {
	a.metricsMu.Lock()
	a.requests[endpoint]++
	a.metricsMu.Unlock()
}

func (a *api) recordDecision(decision router.Decision) {
	a.metricsMu.Lock()
	a.decisions[string(decision)]++
	a.metricsMu.Unlock()
}

func newAPI(app *dynamicrouter.App) *api {
	return &api{
		app:       app,
		sessions:  make(map[string]*streamEntry),
		requests:  make(map[string]int64),
		decisions: make(map[string]int64),
	}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8090", "HTTP listen address")
	mcpConfig := flag.String("mcp", "mcp.toml", "path to mcp.toml")
	ollamaURL := flag.String("ollama", "", "optional Ollama base URL")
	embeddingModel := flag.String("embedding-model", "", "optional Ollama embedding model")
	selectorModel := flag.String("selector-model", "", "optional Ollama tool-selector model")
	tracing := flag.Bool("tracing", false, "emit OpenTelemetry spans for each routing stage (off by default; also enabled by MCP_ROUTER_TRACING=1|true|yes|on)")
	allowOrigin := flag.String("allow-origin", "", "comma-separated web origins whose pages may call the API, e.g. https://app.example.com (default: none)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}
	if err := run(*listen, *mcpConfig, *ollamaURL, *embeddingModel, *selectorModel, *allowOrigin, *tracing); err != nil {
		log.Fatal(err)
	}
}

// run returns instead of exiting, so that its deferred calls stop the MCP servers.
func run(listen, mcpConfig, ollamaURL, embeddingModel, selectorModel, allowOrigin string, tracing bool) error {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // closing the terminal, unless started with nohup
		signals = append(signals, syscall.SIGHUP)
	}
	running, stopRunning := signal.NotifyContext(context.Background(), signals...)
	defer stopRunning()

	options := dynamicrouter.Options{MCPConfigPath: mcpConfig, RouterConfig: router.DefaultConfig()}
	if tracing || telemetry.Enabled() {
		options.RouterConfig.TracingEnabled = true
		shutdownTracing, err := telemetry.Setup(context.Background())
		if err != nil {
			return fmt.Errorf("tracing: %w", err)
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := shutdownTracing(ctx); err != nil {
				log.Printf("tracing shutdown: %v", err)
			}
		}()
	}
	if embeddingModel != "" {
		options.Embedder = &embedding.Ollama{BaseURL: ollamaURL, Model: embeddingModel}
	}
	if selectorModel != "" {
		options.Reranker = &selector.Ollama{BaseURL: ollamaURL, Model: selectorModel}
	}
	app := dynamicrouter.New(options)
	defer app.Close()

	handler := newAPI(app)
	handler.tracing = options.RouterConfig.TracingEnabled
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handler.health)
	mux.HandleFunc("GET /metrics", handler.metrics)
	mux.HandleFunc("GET /v1/tools", handler.tools)
	mux.HandleFunc("GET /v1/servers", handler.servers)
	mux.HandleFunc("POST /v1/route", handler.route)
	mux.HandleFunc("POST /v1/stream", handler.stream)
	mux.HandleFunc("POST /v1/execute", handler.execute)

	token := os.Getenv("ROUTERD_TOKEN")
	guarded, err := guard(mux, listen, token, splitList(allowOrigin))
	if err != nil {
		return err // before any MCP server is started
	}

	// Start limits connecting and building the index itself.
	report, err := app.Start(running)
	if err != nil {
		return err
	}
	log.Printf("MCP servers connected=%v failed=%v", report.Connected, report.Failed)

	server := &http.Server{
		Addr:              listen,
		Handler:           guarded,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Printf("routerd listening on http://%s", listen)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP server failed: %v", err)
		}
	}()

	<-running.Done()
	// Calls that are still running after this get cancelled by app.Close.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), time.Second)
	defer cancelShutdown()
	handler.close()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
	return nil
}

func (a *api) health(response http.ResponseWriter, _ *http.Request) {
	a.recordRequest("/healthz")
	snap := a.app.Registry.Snapshot()
	servers := a.app.ConnectedServers()
	writeJSON(response, http.StatusOK, map[string]any{
		"status":            "ok",
		"registry_version":  snap.Version,
		"tools_count":       len(snap.Tools),
		"connected_servers": servers,
	})
}

func (a *api) tools(response http.ResponseWriter, _ *http.Request) {
	a.recordRequest("/v1/tools")
	snap := a.app.Registry.Snapshot()
	writeJSON(response, http.StatusOK, map[string]any{
		"version": snap.Version,
		"count":   len(snap.Tools),
		"tools":   snap.Tools,
	})
}

func (a *api) servers(response http.ResponseWriter, _ *http.Request) {
	a.recordRequest("/v1/servers")
	servers := a.app.ConnectedServers()
	writeJSON(response, http.StatusOK, map[string]any{
		"count":   len(servers),
		"servers": servers,
	})
}

func (a *api) metrics(response http.ResponseWriter, _ *http.Request) {
	a.recordRequest("/metrics")
	a.metricsMu.Lock()
	reqs := make(map[string]int64, len(a.requests))
	for k, v := range a.requests {
		reqs[k] = v
	}
	decs := make(map[string]int64, len(a.decisions))
	for k, v := range a.decisions {
		decs[k] = v
	}
	a.metricsMu.Unlock()

	a.mu.Lock()
	activeSessions := len(a.sessions)
	a.mu.Unlock()

	snap := a.app.Registry.Snapshot()
	connectedServers := len(a.app.ConnectedServers())

	var b strings.Builder
	b.WriteString("# HELP mcp_router_requests_total Total number of HTTP requests processed\n")
	b.WriteString("# TYPE mcp_router_requests_total counter\n")
	endpoints := []string{"/healthz", "/metrics", "/v1/route", "/v1/stream", "/v1/execute", "/v1/tools", "/v1/servers"}
	for _, ep := range endpoints {
		fmt.Fprintf(&b, "mcp_router_requests_total{endpoint=%q} %d\n", ep, reqs[ep])
	}
	b.WriteString("\n# HELP mcp_router_decisions_total Routing decisions made by the router\n")
	b.WriteString("# TYPE mcp_router_decisions_total counter\n")
	for _, dec := range []string{"selected", "clarify", "no_tool"} {
		fmt.Fprintf(&b, "mcp_router_decisions_total{decision=%q} %d\n", dec, decs[dec])
	}
	b.WriteString("\n# HELP mcp_router_active_sessions Number of active stream RAG sessions\n")
	b.WriteString("# TYPE mcp_router_active_sessions gauge\n")
	fmt.Fprintf(&b, "mcp_router_active_sessions %d\n", activeSessions)

	b.WriteString("\n# HELP mcp_router_registered_tools Total tools loaded in registry\n")
	b.WriteString("# TYPE mcp_router_registered_tools gauge\n")
	fmt.Fprintf(&b, "mcp_router_registered_tools %d\n", len(snap.Tools))

	b.WriteString("\n# HELP mcp_router_connected_servers Total active downstream MCP server connections\n")
	b.WriteString("# TYPE mcp_router_connected_servers gauge\n")
	fmt.Fprintf(&b, "mcp_router_connected_servers %d\n", connectedServers)

	response.Header().Set("Content-Type", "text/plain; version=0.0.4")
	response.WriteHeader(http.StatusOK)
	response.Write([]byte(b.String()))
}

func (a *api) route(response http.ResponseWriter, request *http.Request) {
	a.recordRequest("/v1/route")
	ctx, span := a.startHTTPSpan(request, "routerd.route")
	defer endHTTPSpan(span)
	var input router.RouteRequest
	if err := decodeJSON(response, request, &input); err != nil {
		recordHTTPError(span, err)
		return
	}
	result, err := a.app.Route(ctx, input)
	if err != nil {
		recordHTTPError(span, err)
		writeError(response, http.StatusInternalServerError, err)
		return
	}
	if span != nil {
		span.SetAttributes(
			attribute.String("router.decision", string(result.Decision)),
			attribute.Int("router.candidate_count", len(result.Candidates)),
			attribute.Float64("router.top_score", result.Confidence),
			attribute.Float64("router.margin", result.Margin),
		)
	}
	a.recordDecision(result.Decision)
	writeJSON(response, http.StatusOK, result)
}

func (a *api) stream(response http.ResponseWriter, request *http.Request) {
	a.recordRequest("/v1/stream")
	ctx, span := a.startHTTPSpan(request, "routerd.stream")
	defer endHTTPSpan(span)
	var input streamRequest
	if err := decodeJSON(response, request, &input); err != nil {
		recordHTTPError(span, err)
		return
	}
	if input.SessionID == "" {
		err := fmt.Errorf("session_id is required")
		recordHTTPError(span, err)
		writeError(response, http.StatusBadRequest, err)
		return
	}
	session := a.getSession(input.SessionID)
	prediction, err := session.Update(ctx, streamrag.Event{Transcript: input.Transcript, Context: input.Context, Final: input.Final, Confidence: input.Confidence})
	if err != nil {
		recordHTTPError(span, err)
		if errors.Is(err, context.Canceled) {
			writeError(response, http.StatusConflict, fmt.Errorf("superseded by a newer transcript"))
		} else {
			writeError(response, http.StatusInternalServerError, err)
		}
		return
	}
	if span != nil && prediction.Triggered {
		span.SetAttributes(
			attribute.String("router.decision", string(prediction.Result.Decision)),
			attribute.Int("router.candidate_count", len(prediction.Result.Candidates)),
			attribute.Float64("router.top_score", prediction.Result.Confidence),
			attribute.Float64("router.margin", prediction.Result.Margin),
		)
	}
	if prediction.Triggered {
		a.recordDecision(prediction.Result.Decision)
	}
	if input.Final {
		a.deleteSession(input.SessionID)
	}
	writeJSON(response, http.StatusOK, prediction)
}

func (a *api) execute(response http.ResponseWriter, request *http.Request) {
	a.recordRequest("/v1/execute")
	var input executeRequest
	if err := decodeJSON(response, request, &input); err != nil {
		return
	}
	if input.ToolID == "" {
		writeError(response, http.StatusBadRequest, fmt.Errorf("tool_id is required"))
		return
	}

	tool, found := a.app.Registry.Lookup(input.ToolID)
	if !found {
		writeError(response, http.StatusNotFound, fmt.Errorf("tool %q not found", input.ToolID))
		return
	}

	// Validate arguments against JSON Schema
	if validationErrors := router.ValidateArguments(tool, input.Arguments); len(validationErrors) > 0 {
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(response).Encode(map[string]any{
			"error":             "validation failed",
			"validation_errors": validationErrors,
		})
		return
	}

	// A tool may take longer than the server's WriteTimeout.
	_ = http.NewResponseController(response).SetWriteDeadline(time.Time{})
	result, err := a.app.Call(request.Context(), tool, input.Arguments)
	if err != nil {
		writeError(response, http.StatusInternalServerError, err)
		return
	}
	writeJSON(response, http.StatusOK, result)
}

const routerdTracer = "github.com/kavin-bm/mcp-dynamic-router/cmd/routerd"

func (a *api) startHTTPSpan(request *http.Request, name string) (context.Context, trace.Span) {
	if !a.tracing {
		return request.Context(), nil
	}
	ctx := otel.GetTextMapPropagator().Extract(request.Context(), propagation.HeaderCarrier(request.Header))
	return otel.Tracer(routerdTracer).Start(ctx, name)
}

func endHTTPSpan(span trace.Span) {
	if span != nil {
		span.End()
	}
}

func recordHTTPError(span trace.Span, err error) {
	if span == nil || err == nil {
		return
	}
	span.RecordError(err)
}

func (a *api) getSession(id string) *streamrag.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for sessionID, entry := range a.sessions {
		if now.Sub(entry.lastSeen) > 2*time.Minute {
			entry.session.Close()
			delete(a.sessions, sessionID)
		}
	}
	if entry := a.sessions[id]; entry != nil {
		entry.lastSeen = now
		return entry.session
	}
	session := a.app.NewStream(streamrag.DefaultOptions(), streamrag.Hooks{})
	a.sessions[id] = &streamEntry{session: session, lastSeen: now}
	return session
}

func (a *api) deleteSession(id string) {
	a.mu.Lock()
	entry := a.sessions[id]
	delete(a.sessions, id)
	a.mu.Unlock()
	if entry != nil {
		entry.session.Close()
	}
}

func (a *api) close() {
	a.mu.Lock()
	sessions := a.sessions
	a.sessions = make(map[string]*streamEntry)
	a.mu.Unlock()
	for _, entry := range sessions {
		entry.session.Close()
	}
}

func decodeJSON(response http.ResponseWriter, request *http.Request, target any) error {
	request.Body = http.MaxBytesReader(response, request.Body, 1<<20)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(response, http.StatusBadRequest, fmt.Errorf("invalid JSON: %w", err))
		return err
	}
	return nil
}

func writeError(response http.ResponseWriter, status int, err error) {
	writeJSON(response, status, map[string]string{"error": err.Error()})
}

func writeJSON(response http.ResponseWriter, status int, payload any) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	if err := json.NewEncoder(response).Encode(payload); err != nil {
		log.Printf("write JSON response: %v", err)
	}
}
