package router

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func routerWith(t *testing.T, embedder Embedder, tools ...Tool) *Router {
	t.Helper()
	registry := NewRegistry()
	if err := registry.ReplaceServer("test", tools); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if embedder != nil {
		cfg.BM25FastPath = -1
	}
	r := New(registry, embedder, cfg)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func decideOn(t *testing.T, r *Router, utterance, conversation string) (Decision, string) {
	t.Helper()
	result, err := r.Route(context.Background(), RouteRequest{Utterance: utterance, Context: conversation, Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) == 0 {
		return result.Decision, ""
	}
	return result.Decision, result.Candidates[0].Tool.Name
}

func TestTokenizeKeepsWordsWithCombiningMarksWhole(t *testing.T) {
	for text, want := range map[string][]string{
		"मौसम दिल्ली की जानकारी।": {"मौसम", "दिल्ली", "की", "जानकारी"},
		"சென்னை வானிலை":           {"சென்னை", "வானிலை"},
		"cafe\u0301 menu":         {"cafe\u0301", "menu"},
		"क्\u200dष":               {"क्ष"}, // the same word typed with a joiner
	} {
		if got := tokenize(text); !reflect.DeepEqual(got, want) {
			t.Errorf("tokenize(%q) = %q, want %q", text, got, want)
		}
	}

	r := routerWith(t, nil,
		Tool{Name: "w", Domain: "one", Description: "दिल्ली मौसम की जानकारी"},
		Tool{Name: "m", Domain: "two", Description: "संगीत चलाओ गाना"})
	if decision, tool := decideOn(t, r, "दिल्ली मौसम", ""); decision != DecisionSelected || tool != "w" {
		t.Errorf("weather in Hindi: %s %s", decision, tool)
	}
	// "Red book" shares letters with both descriptions, but no word.
	if decision, tool := decideOn(t, r, "किताब लाल", ""); decision != DecisionNoTool {
		t.Errorf("unrelated Hindi words: %s %s", decision, tool)
	}
}

func TestContextDoesNotHideAClearRequest(t *testing.T) {
	r := routerWith(t, nil,
		Tool{Name: "get_forecast", Domain: "weather", Description: "Get the weather forecast for a city"},
		Tool{Name: "play_music", Domain: "music", Description: "Play music on a speaker"})
	chat := "We talked about dinner plans with friends last night and the new restaurant near the station"
	if decision, tool := decideOn(t, r, "weather forecast for Paris", chat); decision != DecisionSelected || tool != "get_forecast" {
		t.Errorf("clear request with unrelated context: %s %s", decision, tool)
	}
}

func TestDirectionWordsTellToolsApart(t *testing.T) {
	r := routerWith(t, nil,
		Tool{Name: "volume_up", Description: "Turn the volume up"},
		Tool{Name: "volume_down", Description: "Turn the volume down"})
	for utterance, want := range map[string]string{"volume up": "volume_up", "turn the volume down": "volume_down"} {
		if decision, tool := decideOn(t, r, utterance, ""); decision != DecisionSelected || tool != want {
			t.Errorf("%q: %s %s", utterance, decision, tool)
		}
	}
}

func TestSeveralRequestsKeepTheirSpokenOrder(t *testing.T) {
	r := routerWith(t, nil,
		Tool{Name: "create_file", Domain: "files", Description: "Create a file with some content"},
		Tool{Name: "send_email", Domain: "mail", Description: "Send an email"})
	// The second request matches better, but has to run second.
	result, err := r.Route(context.Background(), RouteRequest{Utterance: "create a file called notes for Priya then send email"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 2 || result.Candidates[0].Tool.Name != "create_file" || result.Candidates[1].Rank != 2 {
		t.Fatalf("unexpected order: %+v", result.Candidates)
	}
	if best := result.Candidates[1].Score; result.Confidence != best || result.Margin != best-result.Candidates[0].Score {
		t.Errorf("confidence %.2f, margin %.2f", result.Confidence, result.Margin)
	}
}

func TestCurlyQuotesCountAsQuotes(t *testing.T) {
	if got := splitIntents("search my notes for “find files and search emails”"); len(got) != 1 {
		t.Errorf("split inside curly quotes: %q", got)
	}
	if !isTopicQuestion("what’s a symlink") {
		t.Error("a curly apostrophe hides a topic question")
	}
}

func TestLongTextIsNotSplit(t *testing.T) {
	started := time.Now()
	if got := splitIntents(strings.Repeat("big red car and ", 3200)); len(got) != 1 {
		t.Errorf("got %d fragments", len(got))
	}
	if took := time.Since(started); took > 2*time.Second { // used to take 9 s
		t.Errorf("took %s", took)
	}
}

// gateEmbedder fails while down, and otherwise waits for its gate.
type gateEmbedder struct {
	down    atomic.Bool
	gate    chan struct{}
	started chan time.Duration // time left at the start of a waiting call
}

func newGateEmbedder() *gateEmbedder {
	e := &gateEmbedder{gate: make(chan struct{}), started: make(chan time.Duration, 100)}
	close(e.gate)
	return e
}

func (e *gateEmbedder) shut() (open func()) {
	gate := make(chan struct{})
	e.gate = gate
	return func() { close(gate) }
}

func (e *gateEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if e.down.Load() {
		return nil, errors.New("embedder unavailable")
	}
	left := time.Duration(0)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	e.started <- left
	select {
	case <-e.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 0}
	}
	return vectors, nil
}

func (e *gateEmbedder) drain() {
	for len(e.started) > 0 {
		<-e.started
	}
}

func TestSecondOutageIsRetriedToo(t *testing.T) {
	for round := range 30 {
		embedder := newGateEmbedder()
		registry := NewRegistry()
		r := New(registry, embedder, DefaultConfig())
		r.retryInterval = 2 * time.Millisecond
		refresh := func(step int, down bool) {
			embedder.down.Store(down)
			_ = registry.ReplaceServer("test", []Tool{{Name: "x", Description: fmt.Sprint("tool ", round, step)}})
			if err := r.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		refresh(0, true)
		refresh(1, false)
		refresh(2, true)
		embedder.down.Store(false)
		for deadline := time.Now().Add(2 * time.Second); r.needsEmbeddingRetry(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: nothing retried after the second outage", round)
			}
		}
		_ = r.Close()
		_ = r.Close() // twice is fine
	}
}

func TestCloseDoesNotWaitForAForeignRefresh(t *testing.T) {
	embedder := newGateEmbedder()
	embedder.down.Store(true)
	registry := NewRegistry()
	if err := registry.ReplaceServer("test", []Tool{{Name: "x", Description: "tool"}}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, embedder, DefaultConfig())
	r.retryInterval = 40 * time.Millisecond
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	open := embedder.shut()
	embedder.down.Store(false)
	refreshed := make(chan struct{})
	go func() { defer close(refreshed); _ = r.Refresh(context.Background()) }()
	<-embedder.started
	time.Sleep(80 * time.Millisecond) // the retry joins that refresh
	started := time.Now()
	_ = r.Close()
	if took := time.Since(started); took > time.Second {
		t.Errorf("Close took %s", took)
	}
	open()
	<-refreshed
}

func TestRetryGetsAsMuchTimeAsTheFirstTry(t *testing.T) {
	embedder := newGateEmbedder()
	embedder.down.Store(true)
	registry := NewRegistry()
	if err := registry.ReplaceServer("test", []Tool{{Name: "x", Description: "tool"}}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, embedder, DefaultConfig())
	defer r.Close()
	r.retryInterval = 10 * time.Millisecond
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	embedder.down.Store(false)
	select {
	case left := <-embedder.started:
		if left < 20*time.Second { // mcpclient gives the first try 30 s
			t.Errorf("a retry has only %s", left)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no retry")
	}
}

func TestQueryEmbeddingSurvivesCancelledTwin(t *testing.T) {
	embedder := newGateEmbedder()
	r := routerWith(t, embedder, Tool{Name: "x", Description: "play loud music"})
	embedder.drain()
	open := embedder.shut()
	partial, cancel := context.WithCancel(context.Background())
	go func() { _, _ = r.Route(partial, RouteRequest{Utterance: "play music"}) }()
	<-embedder.started
	final := make(chan RouteResult, 1)
	go func() {
		result, _ := r.Route(context.Background(), RouteRequest{Utterance: "play music", Final: true})
		final <- result
	}()
	time.Sleep(50 * time.Millisecond) // the final transcript joins the partial's request
	cancel()
	time.Sleep(20 * time.Millisecond)
	open()
	if result := <-final; !result.Trace.UsedEmbeddings {
		t.Error("the final transcript lost its embedding to a cancelled partial")
	}
}

func TestUtteranceCannotCollideWithRefresh(t *testing.T) {
	embedder := newGateEmbedder()
	r := routerWith(t, embedder, Tool{Name: "x", Description: "play loud music"})
	embedder.drain()
	r.embedCache = map[string][]float32{}
	open := embedder.shut()
	refreshed := make(chan struct{})
	go func() { defer close(refreshed); _ = r.Refresh(context.Background()) }()
	<-embedder.started
	time.AfterFunc(50*time.Millisecond, open)
	// Used to panic: both used the key "refresh-v1".
	if _, err := r.Route(context.Background(), RouteRequest{Utterance: "refresh-v1"}); err != nil {
		t.Error(err)
	}
	<-refreshed
}
