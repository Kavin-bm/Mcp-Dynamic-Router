package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type toggleEmbedder struct {
	down  atomic.Bool
	calls atomic.Int32
}

func (e *toggleEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.down.Load() {
		return nil, errors.New("embedder unavailable")
	}
	vectors := make([][]float32, len(texts))
	for i := range texts {
		vectors[i] = []float32{1, 0, 0, 0}
	}
	return vectors, nil
}

func TestRefreshFallsBackToLexicalWhenEmbedderDown(t *testing.T) {
	ctx := context.Background()
	registry := NewRegistry()
	weather := Tool{
		ID:          "weather.forecast",
		Server:      "weather",
		Domain:      "weather",
		Name:        "forecast",
		Description: "Get weather forecast for a city",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
	music := Tool{
		ID:          "music.play",
		Server:      "music",
		Domain:      "music",
		Name:        "play",
		Description: "Play music on a speaker",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
	if err := registry.ReplaceServer("weather", []Tool{weather}); err != nil {
		t.Fatal(err)
	}
	if err := registry.ReplaceServer("music", []Tool{music}); err != nil {
		t.Fatal(err)
	}

	embedder := &toggleEmbedder{}
	r := New(registry, embedder, DefaultConfig())
	defer r.Close()
	if err := r.Refresh(ctx); err != nil {
		t.Fatalf("initial Refresh failed: %v", err)
	}
	res, err := r.Route(ctx, RouteRequest{Utterance: "weather forecast"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision != DecisionSelected || res.Candidates[0].Tool.ID != "weather.forecast" {
		t.Fatalf("setup route = %+v", res)
	}

	// Take the embedder down, remove weather, and add calendar (uncached).
	// Refresh must fall back to a lexical-only index so weather is no longer routed.
	calendar := Tool{
		ID:          "calendar.create_event",
		Server:      "calendar",
		Domain:      "calendar",
		Name:        "create_event",
		Description: "Create a calendar event",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
	embedder.down.Store(true)
	registry.RemoveServer("weather")
	if err := registry.ReplaceServer("calendar", []Tool{calendar}); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(ctx); err != nil {
		t.Fatalf("Refresh with down embedder failed: %v", err)
	}
	res, err = r.Route(ctx, RouteRequest{Utterance: "weather forecast"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Candidates {
		if c.Tool.Server == "weather" {
			t.Fatalf("routed to removed tool %s after embedder went down", c.Tool.ID)
		}
	}
	resCal, err := r.Route(ctx, RouteRequest{Utterance: "create calendar event"})
	if err != nil {
		t.Fatal(err)
	}
	if resCal.Decision != DecisionSelected || len(resCal.Candidates) == 0 || resCal.Candidates[0].Tool.ID != "calendar.create_event" {
		t.Fatalf("expected lexical routing to calendar.create_event, got %+v", resCal)
	}
}

type blockingEmbedder struct {
	blockPrefix string
	started     chan struct{}
	release     chan struct{}
	once        sync.Once
}

func (e *blockingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, text := range texts {
		if strings.Contains(text, e.blockPrefix) {
			e.once.Do(func() { close(e.started) })
			select {
			case <-e.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			break
		}
	}
	vectors := make([][]float32, len(texts))
	for i := range texts {
		vectors[i] = []float32{1, 0, 0, 0}
	}
	return vectors, nil
}

func TestSlowOlderRefreshDoesNotOverwriteNewerIndex(t *testing.T) {
	ctx := context.Background()
	registry := NewRegistry()
	weather := Tool{
		ID:          "weather.forecast",
		Server:      "weather",
		Domain:      "weather",
		Name:        "forecast",
		Description: "Get weather forecast for a city",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
	calendar := Tool{
		ID:          "calendar.create_event",
		Server:      "calendar",
		Domain:      "calendar",
		Name:        "create_event",
		Description: "Create a calendar event",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
	if err := registry.ReplaceServer("weather", []Tool{weather}); err != nil {
		t.Fatal(err)
	}

	embedder := &blockingEmbedder{
		blockPrefix: "forecast",
		started:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	r := New(registry, embedder, DefaultConfig())

	slowDone := make(chan error, 1)
	go func() {
		slowDone <- r.Refresh(ctx)
	}()
	<-embedder.started

	// Advance registry to a newer version without weather and refresh immediately.
	registry.RemoveServer("weather")
	if err := registry.ReplaceServer("calendar", []Tool{calendar}); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(ctx); err != nil {
		t.Fatalf("newer Refresh failed: %v", err)
	}

	// Let the slow older Refresh finish and verify it did not overwrite the newer index.
	close(embedder.release)
	if err := <-slowDone; err != nil {
		t.Fatalf("older Refresh failed: %v", err)
	}

	res, err := r.Route(ctx, RouteRequest{Utterance: "create calendar event"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision != DecisionSelected || len(res.Candidates) == 0 || res.Candidates[0].Tool.ID != "calendar.create_event" {
		t.Fatalf("expected newer calendar tool after slow older Refresh completed, got %+v", res)
	}
	resOld, err := r.Route(ctx, RouteRequest{Utterance: "weather forecast"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range resOld.Candidates {
		if c.Tool.Server == "weather" {
			t.Fatalf("slow older Refresh restored removed tool %s", c.Tool.ID)
		}
	}
}

func TestEmbedderOutageRecoversOnTimerAndStopsOnClose(t *testing.T) {
	ctx := context.Background()
	registry := NewRegistry()
	if err := registry.ReplaceServer("weather", []Tool{{
		ID:          "weather.forecast",
		Server:      "weather",
		Domain:      "weather",
		Name:        "forecast",
		Description: "Get weather forecast for a city",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}

	embedder := &toggleEmbedder{}
	embedder.down.Store(true)
	cfg := DefaultConfig()
	cfg.BM25FastPath = -1
	cfg.RouteCacheTTL = 5 * time.Second
	r := New(registry, embedder, cfg)
	r.retryInterval = 20 * time.Millisecond
	defer r.Close()

	if err := r.Refresh(ctx); err != nil {
		t.Fatalf("Refresh with down embedder failed: %v", err)
	}
	res, err := r.Route(ctx, RouteRequest{Utterance: "weather forecast", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Trace.UsedEmbeddings {
		t.Fatal("expected UsedEmbeddings=false during outage")
	}

	// Bring the embedder back; retry timer should recover vectors and stop.
	embedder.down.Store(false)
	deadline := time.Now().Add(2 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		res, err = r.Route(ctx, RouteRequest{Utterance: "weather forecast", Final: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.Trace.UsedEmbeddings {
			recovered = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !recovered {
		t.Fatal("expected embedder retry timer to recover embeddings")
	}

	// Wait briefly and confirm the retry loop exited once embeddings recovered.
	time.Sleep(60 * time.Millisecond)
	callsAfterRecovery := embedder.calls.Load()
	time.Sleep(60 * time.Millisecond)
	if got := embedder.calls.Load(); got != callsAfterRecovery {
		t.Fatalf("retry loop kept calling Embed after recovery: %d -> %d", callsAfterRecovery, got)
	}

	// Also verify Close stops an active outage retry loop cleanly.
	embedder.down.Store(true)
	r2 := New(registry, embedder, cfg)
	r2.retryInterval = 20 * time.Millisecond
	if err := r2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r2.Close(); err != nil {
		t.Fatal(err)
	}
	callsAtClose := embedder.calls.Load()
	time.Sleep(60 * time.Millisecond)
	if got := embedder.calls.Load(); got != callsAtClose {
		t.Fatalf("retry loop kept calling Embed after Close: %d -> %d", callsAtClose, got)
	}
}
