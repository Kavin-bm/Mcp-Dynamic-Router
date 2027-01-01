package router_test

import (
	"context"
	"strings"
	"testing"

	"github.com/kavin-bm/mcp-dynamic-router/router"
	"github.com/kavin-bm/mcp-dynamic-router/streamrag"
)

const deleteContext = "delete the event from my calendar"

// wordEmbedder knows three topics. Like a real model it finds small talk a
// little similar to everything (cosine 0.45).
type wordEmbedder struct{}

func (wordEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	vectors := make([][]float32, len(texts))
	for i, text := range texts {
		vector := []float32{0, 0, 0, 1}
		for axis, words := range [][]string{{"event", "calendar"}, {"weather", "forecast"}, {"file"}} {
			for _, word := range words {
				if strings.Contains(strings.ToLower(text), word) {
					vector[axis] += 2
				}
			}
		}
		vectors[i] = vector
	}
	return vectors, nil
}

// contextReranker finds the delete tool in the context, whatever was said.
type contextReranker struct{}

func (contextReranker) Rerank(_ context.Context, _, conversation string, tools []router.Tool) (map[string]float64, error) {
	scores := make(map[string]float64)
	for _, tool := range tools {
		if strings.Contains(conversation, "delete") && strings.HasPrefix(tool.Name, "delete") {
			scores[tool.ID] = 1
		} else {
			scores[tool.ID] = 0
		}
	}
	return scores, nil
}

func contextRouter(t *testing.T, change func(*router.Config), embedder router.Embedder, options ...router.Option) *router.Router {
	t.Helper()
	registry := router.NewRegistry()
	for server, tools := range map[string][]router.Tool{
		"calendar": {{Name: "delete_event", Description: "Delete an event from the calendar"}, {Name: "list_events", Description: "List calendar events"}},
		"weather":  {{Name: "get_forecast", Description: "Get the weather forecast for a city"}},
		"files":    {{Name: "delete_file", Description: "Delete a file"}},
	} {
		if err := registry.ReplaceServer(server, tools); err != nil {
			t.Fatal(err)
		}
	}
	cfg := router.DefaultConfig()
	if change != nil {
		change(&cfg)
	}
	r := router.New(registry, embedder, cfg, options...)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestContextAloneNeverRunsATool(t *testing.T) {
	eagerFastPath := func(cfg *router.Config) { cfg.BM25FastPath = 0.35 }
	withoutContext := func(cfg *router.Config) { cfg.IncludeContext = false }
	for name, r := range map[string]*router.Router{
		"words":      contextRouter(t, nil, nil),
		"fast path":  contextRouter(t, eagerFastPath, nil),
		"embeddings": contextRouter(t, nil, wordEmbedder{}),
		"reranker":   contextRouter(t, nil, wordEmbedder{}, router.WithReranker(contextReranker{})),
		// The reranker is given the context even when scoring ignores it.
		"reranker, context not scored": contextRouter(t, withoutContext, nil, router.WithReranker(contextReranker{})),
	} {
		t.Run(name, func(t *testing.T) {
			for utterance, want := range map[string]router.Decision{"thanks": router.DecisionNoTool, "hello": router.DecisionNoTool, "ok": router.DecisionNoTool, "": router.DecisionNoTool} {
				result, err := r.Route(context.Background(), router.RouteRequest{Utterance: utterance, Context: deleteContext, Final: true})
				if err != nil {
					t.Fatal(err)
				}
				if result.Decision != want {
					t.Errorf("%q: %s %.2f %+v", utterance, result.Decision, result.Confidence, result.Candidates)
				}
			}
			result, err := r.Route(context.Background(), router.RouteRequest{Utterance: "what about tomorrow", Context: "get the weather forecast for Paris"})
			if err != nil {
				t.Fatal(err)
			}
			if result.Decision == router.DecisionSelected {
				t.Errorf("follow-up: %+v", result)
			}
		})
	}
}

func TestContextRaisesWeakEvidenceToAQuestionOnly(t *testing.T) {
	r := contextRouter(t, nil, nil)
	utterance := "could the event maybe disappear completely somehow tonight"
	alone, err := r.Route(context.Background(), router.RouteRequest{Utterance: utterance})
	if err != nil {
		t.Fatal(err)
	}
	if alone.Decision != router.DecisionNoTool || alone.Confidence == 0 {
		t.Fatalf("setup: expected weak evidence, got %s %.2f", alone.Decision, alone.Confidence)
	}
	result, err := r.Route(context.Background(), router.RouteRequest{Utterance: utterance, Context: strings.Repeat(deleteContext+" ", 3)})
	if err != nil {
		t.Fatal(err)
	}
	if result.Decision != router.DecisionClarify || result.Candidates[0].Tool.Name != "delete_event" {
		t.Errorf("got %s %.2f %+v", result.Decision, result.Confidence, result.Candidates)
	}
}

func TestContextDecidesBetweenSupportedTools(t *testing.T) {
	r := contextRouter(t, nil, nil)
	alone, err := r.Route(context.Background(), router.RouteRequest{Utterance: "delete that one"})
	if err != nil {
		t.Fatal(err)
	}
	if alone.Decision != router.DecisionClarify {
		t.Fatalf("setup: expected a tie, got %s %+v", alone.Decision, alone.Candidates)
	}
	result, err := r.Route(context.Background(), router.RouteRequest{Utterance: "delete that one", Context: "the calendar event"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Decision != router.DecisionSelected || result.Candidates[0].Tool.Name != "delete_event" {
		t.Errorf("got %s %.2f %+v", result.Decision, result.Confidence, result.Candidates)
	}
}

func TestRerankerCanStillVoteAToolDownWithContext(t *testing.T) {
	r := contextRouter(t, func(cfg *router.Config) { cfg.BM25FastPath = -1 }, nil, router.WithReranker(contextReranker{}))
	result, err := r.Route(context.Background(), router.RouteRequest{Utterance: "weather forecast", Context: "small talk"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Confidence > 0.5 { // 1.00 from words, 0 from the reranker with weight 0.65
		t.Errorf("the reranker's vote was lost: %.2f", result.Confidence)
	}
}

func TestStreamNeverCommitsToContextAlone(t *testing.T) {
	session := streamrag.New(contextRouter(t, nil, nil), streamrag.Options{MinPartialCharacters: 1}, streamrag.Hooks{})
	defer session.Close()
	for _, final := range []bool{false, false, true} {
		prediction, err := session.Update(context.Background(), streamrag.Event{Transcript: "thanks", Context: deleteContext, Final: final})
		if err != nil {
			t.Fatal(err)
		}
		if prediction.Stable || prediction.Result.Decision != router.DecisionNoTool {
			t.Errorf("final=%v: %+v", final, prediction)
		}
	}
}

func TestMergedQuestionHasThreeRankedCandidates(t *testing.T) {
	registry := router.NewRegistry()
	for server, names := range map[string][]string{"mail": {"send_mail", "read_mail", "move_mail"}, "notes": {"send_note", "read_note", "move_note"}} {
		tools := make([]router.Tool, len(names))
		for i, name := range names {
			tools[i] = router.Tool{Name: name}
		}
		if err := registry.ReplaceServer(server, tools); err != nil {
			t.Fatal(err)
		}
	}
	r := router.New(registry, nil, router.DefaultConfig())
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	result, err := r.Route(context.Background(), router.RouteRequest{Utterance: "mail then note"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Decision != router.DecisionClarify || len(result.Candidates) != 3 {
		t.Fatalf("got %s with %d candidates", result.Decision, len(result.Candidates))
	}
	servers, tools := map[string]bool{}, map[string]bool{}
	for i, candidate := range result.Candidates {
		servers[candidate.Tool.Server], tools[candidate.Tool.ID] = true, true
		if candidate.Rank != i+1 {
			t.Errorf("candidate %d has rank %d", i, candidate.Rank)
		}
	}
	if len(servers) != 2 || len(tools) != 3 {
		t.Errorf("each request needs a candidate, none twice: %+v", result.Candidates)
	}
}
