package router

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestStopWordsDropCommonEvidenceWords(t *testing.T) {
	tokens := tokenize("Book a meeting with Priya on Friday, who can do what?")
	want := []string{"book", "meet", "priya", "friday"}
	if !reflect.DeepEqual(tokens, want) {
		t.Fatalf("tokenize = %v, want %v", tokens, want)
	}

	registry := NewRegistry()
	if err := registry.ReplaceServer("music", []Tool{{
		ID:          "music.play",
		Server:      "music",
		Domain:      "music",
		Name:        "play_music",
		Description: "Play music on a speaker with your voice, who can listen in.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, nil, DefaultConfig())
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := r.Route(context.Background(), RouteRequest{Utterance: "Book a meeting with Priya on Friday", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision != DecisionNoTool || res.Confidence != 0 {
		t.Fatalf("expected no_tool with 0 confidence on stop-word overlap only, got %+v", res)
	}
}

func TestAbsoluteScoresAndFastPathDoNotInflateWeakOrLongMatches(t *testing.T) {
	registry := NewRegistry()
	if err := registry.ReplaceServer("email", []Tool{{
		ID:          "email.send",
		Server:      "email",
		Domain:      "email",
		Name:        "send_email",
		Description: "Send an email message to a recipient.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, nil, DefaultConfig())
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Long unrelated sentence sharing a single word ("send") must stay weak and not fast-path.
	longWeak, err := r.Route(context.Background(), RouteRequest{
		Utterance: "we talked about whether to send a physical postcard from our mountain vacation cabin",
		Final:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if longWeak.Decision != DecisionNoTool {
		t.Fatalf("long weak match should be no_tool, got %+v", longWeak)
	}
	if longWeak.Confidence >= 0.34 {
		t.Fatalf("long weak match confidence %.3f should be < 0.34", longWeak.Confidence)
	}

	// Partial match on fast path must report actual score rather than flat 1.0.
	cfg := DefaultConfig()
	cfg.BM25FastPath = 0.20
	rFast := New(registry, nil, cfg)
	if err := rFast.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	partial, err := rFast.Route(context.Background(), RouteRequest{
		Utterance: "send email to priya@example.com about vacation",
		Final:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if partial.Decision != DecisionSelected || partial.Confidence >= 1.0 {
		t.Fatalf("expected selected with non-flat confidence < 1.0, got %+v", partial)
	}
}

func TestCosine01MapsOrthogonalAndUnrelatedToZero(t *testing.T) {
	if got := cosine01([]float32{1, 0, 0}, []float32{0, 1, 0}, 0.40, 0.75); got != 0 {
		t.Fatalf("orthogonal vectors: cosine01 = %.4f, want 0", got)
	}
	if got := cosine01([]float32{1, 0}, []float32{-1, 0}, 0.40, 0.75); got != 0 {
		t.Fatalf("opposite vectors: cosine01 = %.4f, want 0", got)
	}
	if got := cosine01([]float32{1, 2, 3}, []float32{1, 2, 3}, 0.40, 0.75); got != 1 {
		t.Fatalf("identical vectors: cosine01 = %.4f, want 1", got)
	}
	// ~0.40 baseline cosine (typical unrelated pair in dense embedders) should land near 0.
	if got := cosine01([]float32{1, 0}, []float32{0.40, 0.9165}, 0.40, 0.75); got > 0.05 {
		t.Fatalf("0.40 cosine baseline: cosine01 = %.4f, want <= 0.05", got)
	}
}

func TestBareAndDoesNotSplitNounPairsOrSingleRequests(t *testing.T) {
	if got := splitIntents("Trinidad and Tobago"); len(got) != 1 || got[0] != "Trinidad and Tobago" {
		t.Fatalf("splitIntents(Trinidad and Tobago) = %v, want single fragment", got)
	}
	if got := splitIntents(`search my notes for "supply and demand"`); len(got) != 1 {
		t.Fatalf("quoted 'and' should not split: %v", got)
	}

	registry := NewRegistry()
	if err := registry.ReplaceServer("spotify", []Tool{{
		ID:          "spotify.search",
		Server:      "spotify",
		Domain:      "spotify",
		Name:        "search_music",
		Description: "Search for tracks, albums, and artists on Spotify.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := registry.ReplaceServer("weather", []Tool{weatherTool()}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, nil, DefaultConfig())
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// "Simon and Garfunkel" is one entity inside a Spotify request.
	res, err := r.Route(context.Background(), RouteRequest{Utterance: "search Spotify for Simon and Garfunkel", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision != DecisionSelected || len(res.Candidates) == 0 || res.Candidates[0].Tool.ID != "spotify.search" || strings.HasPrefix(res.Reason, "multi-intent") {
		t.Fatalf("expected single spotify.search route, got %+v", res)
	}

	// Two genuine requests joined by "and" must still split.
	both, err := r.Route(context.Background(), RouteRequest{Utterance: "check weather forecast and search Spotify music", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if both.Decision != DecisionSelected || len(both.Candidates) != 2 {
		t.Fatalf("expected 2 candidates for two genuine requests, got %+v", both)
	}
}

func TestTopicQuestionsNeverAct(t *testing.T) {
	registry := NewRegistry()
	if err := registry.ReplaceServer("github", []Tool{{
		ID:          "github.create_branch",
		Server:      "github",
		Domain:      "github",
		Name:        "create_branch",
		Description: "Create a new branch in a GitHub repository.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := registry.ReplaceServer("filesystem", []Tool{{
		ID:          "filesystem.list_directory",
		Server:      "filesystem",
		Domain:      "filesystem",
		Name:        "list_directory",
		Description: "List files and directories, including symlink entries.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	r := New(registry, nil, DefaultConfig())
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, utterance := range []string{
		"what's a symlink",
		"how does git branching work",
		"why do branches diverge",
		"explain repository branching",
		"is git better than mercurial",
	} {
		res, err := r.Route(context.Background(), RouteRequest{Utterance: utterance, Final: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision == DecisionSelected {
			t.Fatalf("%q should never act (got selected: %+v)", utterance, res)
		}
	}
}

type fixedPairEmbedder struct {
	queryVec []float32
	toolVec  []float32
}

func (e fixedPairEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if text == "unmatched query" {
			out[i] = e.queryVec
		} else {
			out[i] = e.toolVec
		}
	}
	return out, nil
}

func TestCosineConfigOverrides(t *testing.T) {
	registry := NewRegistry()
	if err := registry.ReplaceServer("weather", []Tool{weatherTool()}); err != nil {
		t.Fatal(err)
	}
	// cos = 0.60 between [1, 0] and [0.6, 0.8]
	emb := fixedPairEmbedder{queryVec: []float32{1, 0}, toolVec: []float32{0.6, 0.8}}

	cfgDefault := DefaultConfig()
	rDefault := New(registry, emb, cfgDefault)
	if err := rDefault.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	resDefault, err := rDefault.Route(context.Background(), RouteRequest{Utterance: "unmatched query", Final: true})
	if err != nil {
		t.Fatal(err)
	}

	cfgCustom := DefaultConfig()
	cfgCustom.CosineFloor = 0.65
	cfgCustom.CosineCeiling = 0.90
	rCustom := New(registry, emb, cfgCustom)
	if err := rCustom.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	resCustom, err := rCustom.Route(context.Background(), RouteRequest{Utterance: "unmatched query", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if resDefault.Confidence <= 0 || resCustom.Confidence != 0 {
		t.Fatalf("expected default floor (0.40) > 0 and custom floor (0.65) == 0, got default=%.3f custom=%.3f", resDefault.Confidence, resCustom.Confidence)
	}
}
