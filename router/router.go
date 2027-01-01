package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/singleflight"
)

type compiledIndex struct {
	version       uint64
	tools         []Tool
	toolDocuments []string
	toolLexical   *lexicalIndex
	toolVectors   [][]float32
	domains       []string
	domainDocs    []string
	domainLexical *lexicalIndex
	domainVectors [][]float32
	domainTools   map[string][]int
}

type routeCacheEntry struct {
	result    RouteResult
	expiresAt time.Time
}

const (
	defaultEmbedRetryInterval = 30 * time.Second
	embedRetryTimeout         = 30 * time.Second
	// Longer texts are not a list of requests, and looking for one in them
	// takes time that grows with the square of the length.
	maxSplitBytes = 2000
)

// Router is safe for concurrent Route calls. Refresh creates a new immutable
// index and swaps it in only after compilation succeeds.
type Router struct {
	registry      *Registry
	embedder      Embedder
	reranker      Reranker
	cfg           Config
	mu            sync.RWMutex
	index         *compiledIndex
	sf            singleflight.Group
	embedCache    map[string][]float32
	cacheMu       sync.Mutex
	routeCache    map[string]routeCacheEntry
	routeCacheMu  sync.RWMutex
	retryInterval time.Duration
	retryMu       sync.Mutex
	retryRunning  bool
	retryClosed   bool
	retryCancel   context.CancelFunc
	retryWait     sync.WaitGroup
}

// New returns a Router without an index; call Refresh to build it. With an
// embedder, call Close when done: after an outage a goroutine keeps trying the
// embedder until it answers or the Router is closed.
func New(registry *Registry, embedder Embedder, cfg Config, options ...Option) *Router {
	defaults := DefaultConfig()
	if cfg.MaxDomainTools <= 0 {
		cfg.MaxDomainTools = defaults.MaxDomainTools
	}
	if cfg.DomainTopK <= 0 {
		cfg.DomainTopK = defaults.DomainTopK
	}
	if cfg.CandidateTopK <= 0 {
		cfg.CandidateTopK = defaults.CandidateTopK
	}
	if cfg.LexicalWeight == 0 && cfg.SemanticWeight == 0 {
		cfg.LexicalWeight, cfg.SemanticWeight = defaults.LexicalWeight, defaults.SemanticWeight
	}
	if cfg.MinConfidence == 0 {
		cfg.MinConfidence = defaults.MinConfidence
	} else if cfg.MinConfidence < 0 {
		cfg.MinConfidence = 0
	}
	if cfg.MinClarify == 0 {
		cfg.MinClarify = defaults.MinClarify
	} else if cfg.MinClarify < 0 {
		cfg.MinClarify = 0
	}
	if cfg.MinClarify > cfg.MinConfidence {
		cfg.MinClarify = cfg.MinConfidence
	}
	if cfg.MinMargin == 0 {
		cfg.MinMargin = defaults.MinMargin
	} else if cfg.MinMargin < 0 {
		cfg.MinMargin = 0
	}
	if cfg.RerankerWeight == 0 {
		cfg.RerankerWeight = defaults.RerankerWeight
	} else if cfg.RerankerWeight < 0 {
		cfg.RerankerWeight = 0
	}
	if cfg.BM25FastPath == 0 {
		cfg.BM25FastPath = defaults.BM25FastPath
	} else if cfg.BM25FastPath < 0 {
		cfg.BM25FastPath = 0
	}
	if cfg.CosineFloor == 0 {
		cfg.CosineFloor = defaults.CosineFloor
	} else if cfg.CosineFloor < 0 {
		cfg.CosineFloor = 0
	}
	if cfg.CosineCeiling == 0 {
		cfg.CosineCeiling = defaults.CosineCeiling
	}
	if cfg.CosineCeiling <= cfg.CosineFloor {
		cfg.CosineCeiling = math.Max(cfg.CosineFloor+0.01, defaults.CosineCeiling)
	}
	if cfg.RouteCacheTTL == 0 {
		cfg.RouteCacheTTL = defaults.RouteCacheTTL
	}
	result := &Router{
		registry:      registry,
		embedder:      embedder,
		cfg:           cfg,
		embedCache:    make(map[string][]float32),
		routeCache:    make(map[string]routeCacheEntry),
		retryInterval: defaultEmbedRetryInterval,
	}
	for _, option := range options {
		option(result)
	}
	result.loadEmbeddingCache()
	return result
}

// Close stops any background embedder retry timer and waits for it to exit.
func (r *Router) Close() error {
	r.retryMu.Lock()
	r.retryClosed = true
	cancel := r.retryCancel
	r.retryMu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.retryWait.Wait()
	return nil
}

type Option func(*Router)

func WithReranker(reranker Reranker) Option {
	return func(router *Router) { router.reranker = reranker }
}

func (r *Router) Refresh(ctx context.Context) error {
	snapshot := r.registry.Snapshot()
	r.mu.RLock()
	built := r.index != nil
	r.mu.RUnlock()
	// At startup an empty registry is a mistake. Later it means every tool was
	// removed, and the old index must not keep routing to them.
	if len(snapshot.Tools) == 0 && !built {
		return fmt.Errorf("cannot build router index: registry is empty")
	}

	// Collapse concurrent Refresh calls for the same registry version into a
	// single build pass. This prevents duplicate Embed calls when multiple
	// server notifications fire simultaneously.
	sfKey := fmt.Sprintf("refresh-v%d", snapshot.Version)
	_, err, _ := r.sf.Do(sfKey, func() (any, error) {
		index := &compiledIndex{version: snapshot.Version, tools: snapshot.Tools, domainTools: make(map[string][]int)}
		lexicalToolDocs := make([]string, 0, len(snapshot.Tools))
		domainDocuments := make(map[string][]string)
		for toolIndex, tool := range snapshot.Tools {
			domain := ExtractDomain(tool)
			index.domainTools[domain] = append(index.domainTools[domain], toolIndex)
			embedDoc := buildToolDocument(tool, domain, 1)
			lexicalDoc := buildToolDocument(tool, domain, 2)
			index.toolDocuments = append(index.toolDocuments, embedDoc)
			lexicalToolDocs = append(lexicalToolDocs, lexicalDoc)
			domainDocuments[domain] = append(domainDocuments[domain], embedDoc)
		}
		for domain := range domainDocuments {
			index.domains = append(index.domains, domain)
		}
		sort.Strings(index.domains)
		for _, domain := range index.domains {
			index.domainDocs = append(index.domainDocs, splitIdentifier(domain)+" "+strings.Join(domainDocuments[domain], " "))
		}
		index.toolLexical = newLexicalIndex(lexicalToolDocs)
		index.domainLexical = newLexicalIndex(index.domainDocs)

		if r.embedder != nil && len(index.toolDocuments) > 0 {
			if err := r.populateEmbeddings(ctx, index); err != nil {
				log.Printf("[Router] Warning: failed to embed descriptions (%v); building lexical-only index", err)
				index.toolVectors = nil
				index.domainVectors = nil
			}
		}

		r.mu.Lock()
		stale := r.index != nil && r.index.version > index.version
		if !stale {
			r.index = index
		}
		r.mu.Unlock()
		if stale {
			return nil, nil
		}
		r.clearRouteCache()

		if r.embedder != nil && (len(index.toolDocuments) == 0 || index.toolVectors != nil) {
			r.pruneEmbeddingCache(index)
		} else if r.embedder != nil && len(index.toolDocuments) > 0 && index.toolVectors == nil {
			r.ensureRetryLoop()
		}
		return nil, nil
	})
	return err
}

func (r *Router) needsEmbeddingRetry() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.embedder != nil && r.index != nil && len(r.index.toolDocuments) > 0 && r.index.toolVectors == nil
}

// keepRetrying ends the retry loop once the index has vectors. It decides under
// retryMu, so an outage that starts at the same moment either keeps this loop
// going or starts a new one in ensureRetryLoop.
func (r *Router) keepRetrying() bool {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	if r.needsEmbeddingRetry() {
		return true
	}
	r.retryRunning = false
	r.retryCancel()
	return false
}

func (r *Router) ensureRetryLoop() {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	if r.retryClosed || r.retryRunning {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.retryRunning = true
	r.retryCancel = cancel
	r.retryWait.Add(1)
	go r.retryEmbeddings(ctx)
}

func (r *Router) retryEmbeddings(ctx context.Context) {
	defer r.retryWait.Done()
	ticker := time.NewTicker(r.retryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !r.keepRetrying() {
			return
		}
		attemptCtx, cancel := context.WithTimeout(ctx, embedRetryTimeout)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = r.Refresh(attemptCtx)
		}()
		// Refresh can join one that was started with another context, and Close
		// must not wait for that.
		select {
		case <-done:
		case <-ctx.Done():
		}
		cancel()
	}
}

func (r *Router) populateEmbeddings(ctx context.Context, index *compiledIndex) error {
	toolVectors, err := r.embedBatch(ctx, index.toolDocuments)
	if err != nil {
		return fmt.Errorf("embed tool descriptions: %w", err)
	}
	domainVectors, err := r.embedBatch(ctx, index.domainDocs)
	if err != nil {
		return fmt.Errorf("embed domain descriptions: %w", err)
	}
	if len(toolVectors) != len(index.tools) || len(domainVectors) != len(index.domains) {
		return fmt.Errorf("embedder returned an unexpected vector count")
	}
	index.toolVectors, index.domainVectors = toolVectors, domainVectors
	return nil
}

func (r *Router) pruneEmbeddingCache(index *compiledIndex) {
	r.mu.RLock()
	current := r.index == index
	r.mu.RUnlock()
	if !current {
		return
	}

	validTexts := make(map[string]struct{}, len(index.toolDocuments)+len(index.domainDocs))
	for _, text := range index.toolDocuments {
		validTexts[text] = struct{}{}
	}
	for _, text := range index.domainDocs {
		validTexts[text] = struct{}{}
	}
	r.cacheMu.Lock()
	for k := range r.embedCache {
		if _, ok := validTexts[k]; !ok {
			delete(r.embedCache, k)
		}
	}
	r.cacheMu.Unlock()
	r.saveEmbeddingCache()
}

func (r *Router) Route(ctx context.Context, request RouteRequest) (result RouteResult, err error) {
	ctx = r.withTracing(ctx)
	var span traceSpan
	ctx, span = r.startStage(ctx, spanRoute,
		attribute.Int("router.utterance_chars", utf8.RuneCountInString(strings.TrimSpace(request.Utterance))),
		attribute.Bool("router.has_context", strings.TrimSpace(request.Context) != ""),
		attribute.Bool("router.final", request.Final),
	)
	defer func() {
		if err == nil {
			annotateResult(span, result)
		}
		finishSpan(span, err)
	}()

	query := strings.TrimSpace(request.Utterance)
	contextStr := strings.TrimSpace(request.Context)
	_, cacheSpan := r.startStage(ctx, spanCache)
	cached, found := r.lookupRouteCache(query, contextStr)
	if found {
		setStageAttrs(cacheSpan, attribute.Bool(attrCacheHit, true))
		finishSpan(cacheSpan, nil)
		result = cached
		return result, nil
	}
	setStageAttrs(cacheSpan, attribute.Bool(attrCacheHit, false))
	finishSpan(cacheSpan, nil)

	fragments, usedBareAnd := splitIntentsWithKind(request.Utterance)
	if len(fragments) <= 1 {
		result, err = r.routeSingle(ctx, request)
		if err != nil {
			return RouteResult{}, err
		}
		if result.Decision != DecisionNoTool && r.cfg.RouteCacheTTL > 0 {
			r.writeRouteCache(query, contextStr, result, r.cfg.RouteCacheTTL)
		}
		return result, nil
	}

	_, splitSpan := r.startStage(ctx, spanIntent, attribute.Int("router.fragment_count", len(fragments)))
	finishSpan(splitSpan, nil)

	log.Printf("[Router] Multi-intent detected: %d fragments: %v", len(fragments), fragments)
	results := make([]RouteResult, len(fragments))
	type routeJobResult struct {
		index  int
		result RouteResult
		err    error
	}
	ch := make(chan routeJobResult, len(fragments))
	var wg sync.WaitGroup
	for idx, frag := range fragments {
		wg.Add(1)
		go func(i int, f string) {
			defer wg.Done()
			req := request
			req.Utterance = f
			fragCtx, fragSpan := r.startStage(ctx, spanFragment,
				attribute.Int("router.fragment_index", i),
				attribute.Int("router.utterance_chars", utf8.RuneCountInString(strings.TrimSpace(f))),
			)
			res, fragErr := r.routeSingle(fragCtx, req)
			if fragErr == nil {
				annotateResult(fragSpan, res)
			}
			finishSpan(fragSpan, fragErr)
			ch <- routeJobResult{index: i, result: res, err: fragErr}
		}(idx, frag)
	}
	wg.Wait()
	close(ch)

	for job := range ch {
		if job.err != nil {
			return RouteResult{}, job.err
		}
		results[job.index] = job.result
	}
	if usedBareAnd && !allRequestsSelected(results) {
		result, err = r.routeSingle(ctx, request)
		if err != nil {
			return RouteResult{}, err
		}
		if result.Decision != DecisionNoTool && r.cfg.RouteCacheTTL > 0 {
			r.writeRouteCache(query, contextStr, result, r.cfg.RouteCacheTTL)
		}
		return result, nil
	}
	_, mergeSpan := r.startStage(ctx, spanMerge, attribute.Int("router.fragment_count", len(results)))
	merged := mergeRouteResults(results)
	annotateResult(mergeSpan, merged)
	finishSpan(mergeSpan, nil)
	if merged.Decision != DecisionNoTool && r.cfg.RouteCacheTTL > 0 {
		r.writeRouteCache(query, contextStr, merged, r.cfg.RouteCacheTTL)
	}
	result = merged
	return result, nil
}

func (r *Router) routeSingle(ctx context.Context, request RouteRequest) (RouteResult, error) {
	started := time.Now()
	r.mu.RLock()
	index := r.index
	r.mu.RUnlock()
	if index == nil {
		return RouteResult{}, fmt.Errorf("router index is not built; call Refresh first")
	}
	// The utterance alone decides which tools may run. Context only helps to
	// choose between them, see withContext.
	queries := []string{strings.TrimSpace(request.Utterance)}
	if r.cfg.IncludeContext && strings.TrimSpace(request.Context) != "" {
		queries = append(queries, queries[0]+" context "+request.Context)
	}
	if queries[0] == "" {
		result := RouteResult{Decision: DecisionNoTool, Reason: "empty utterance"}
		r.finishDecide(ctx, result)
		return result, nil
	}

	// Try BM25 Fast-Path on absolute [0, 1] query-coverage scores.
	if r.cfg.BM25FastPath > 0 {
		toolLexicalScores := index.toolLexical.scores(queries[0])
		bestIdx, bestScore, secondScore := topTwoScores(toolLexicalScores)
		margin := bestScore - secondScore
		if bestIdx == -1 {
			margin = 0
		} else if len(toolLexicalScores) == 1 {
			margin = bestScore
		}

		_, fastSpan := r.startStage(ctx, spanFastPath, attribute.Float64("router.bm25_threshold", r.cfg.BM25FastPath))
		if bestIdx != -1 && bestScore >= r.cfg.BM25FastPath && bestScore >= r.cfg.MinConfidence && margin >= r.cfg.MinMargin && !isTopicQuestion(request.Utterance) {
			bestTool := index.tools[bestIdx]
			candidate := Candidate{
				Tool:         bestTool,
				Score:        bestScore,
				LexicalScore: bestScore,
				Rank:         1,
			}
			selectLatency := time.Since(started)
			result := RouteResult{
				Decision:   DecisionSelected,
				Confidence: bestScore,
				Margin:     margin,
				Candidates: []Candidate{candidate},
				Reason:     fmt.Sprintf("fast-path: top candidate passed lexical BM25 threshold (score=%.2f >= %.2f)", bestScore, r.cfg.BM25FastPath),
				Trace: Trace{
					RegistryVersion: index.version,
					Domains:         []string{ExtractDomain(bestTool)},
					DomainLatency:   0,
					SelectLatency:   selectLatency,
					TotalLatency:    time.Since(started),
					UsedEmbeddings:  false,
					UsedReranker:    false,
				},
			}
			setStageAttrs(fastSpan,
				attribute.Bool(attrFastPath, true),
				attribute.Float64("router.bm25_score", bestScore),
				attribute.String("router.tool_id", bestTool.ID),
			)
			annotateResult(fastSpan, result)
			finishSpan(fastSpan, nil)
			r.finishDecide(ctx, result)
			return result, nil
		}
		recorded := bestScore
		if bestIdx == -1 {
			recorded = 0
		}
		setStageAttrs(fastSpan, attribute.Bool(attrFastPath, false), attribute.Float64("router.bm25_score", recorded))
		finishSpan(fastSpan, nil)
	}

	domainStarted := time.Now()
	domainCtx, domainSpan := r.startStage(ctx, spanDomain)
	var embedSpan traceSpan
	if r.embedder != nil && len(index.domainVectors) > 0 {
		_, embedSpan = r.startStage(domainCtx, spanEmbed)
	}
	queryVectors, err := r.embedQueries(domainCtx, index, queries)
	usedEmbeddings := len(queryVectors) > 0
	if embedSpan != nil {
		if err != nil {
			setStageAttrs(embedSpan, attribute.Bool("router.embedding_fallback", true))
			finishSpan(embedSpan, err)
		} else {
			setStageAttrs(embedSpan, attribute.Bool("router.used_embeddings", usedEmbeddings))
			finishSpan(embedSpan, nil)
		}
	}
	if err != nil {
		log.Printf("[Router] Warning: semantic embedding failed (%v); falling back to lexical routing", err)
	}
	own := r.scoreIndex(index, queries[0], vectorAt(queryVectors, 0))
	selectedDomains, allowedTools := r.selectDomains(index, rankedIndices(own.domains), own.tools)
	scored := own
	if len(queries) > 1 {
		both := r.scoreIndex(index, queries[1], vectorAt(queryVectors, 1))
		// Add the domains that context points at, without losing those that the
		// utterance names.
		moreDomains, moreTools := r.selectDomains(index, rankedIndices(both.domains), both.tools)
		for _, domain := range moreDomains {
			if !slices.Contains(selectedDomains, domain) {
				selectedDomains = append(selectedDomains, domain)
			}
		}
		maps.Copy(allowedTools, moreTools)
		scored = r.withContext(own, both)
	}
	domainLatency := time.Since(domainStarted)
	setStageAttrs(domainSpan,
		attribute.Int("router.domain_count", len(selectedDomains)),
		attribute.StringSlice("router.selected_domains", selectedDomains),
		attribute.Int("router.domain_tool_count", len(allowedTools)),
		attribute.Bool("router.used_embeddings", usedEmbeddings),
	)
	finishSpan(domainSpan, nil)

	selectStarted := time.Now()
	selectCtx, selectSpan := r.startStage(ctx, spanSelect)
	toolScores := slices.Clone(scored.tools)
	usedReranker := false
	if r.reranker != nil {
		shortlist := make([]Tool, 0, len(allowedTools))
		for toolIndex := range allowedTools {
			shortlist = append(shortlist, index.tools[toolIndex])
		}
		_, rerankSpan := r.startStage(selectCtx, spanRerank, attribute.Int(attrCandidateCount, len(shortlist)))
		reranked, rerankErr := r.reranker.Rerank(selectCtx, request.Utterance, request.Context, shortlist)
		if rerankErr != nil {
			setStageAttrs(rerankSpan, attribute.Bool("router.reranker_fallback", true))
			finishSpan(rerankSpan, rerankErr)
			log.Printf("[Router] Warning: reranker failed (%v); falling back to preliminary scores", rerankErr)
		} else {
			usedReranker = true
			weight := math.Max(0, math.Min(1, r.cfg.RerankerWeight))
			for toolIndex := range allowedTools {
				if score, exists := reranked[index.tools[toolIndex].ID]; exists {
					toolScores[toolIndex] = (1-weight)*toolScores[toolIndex] + weight*math.Max(0, math.Min(1, score))
					if strings.TrimSpace(request.Context) != "" { // the reranker saw it too
						toolScores[toolIndex] = math.Min(toolScores[toolIndex], r.contextLimit(own, toolIndex))
					}
				}
			}
			finishSpan(rerankSpan, nil)
		}
	}
	candidates := make([]Candidate, 0, len(allowedTools))
	for toolIndex := range allowedTools {
		candidates = append(candidates, Candidate{Tool: index.tools[toolIndex], Score: toolScores[toolIndex], LexicalScore: own.toolLexical[toolIndex], SemanticScore: own.toolSemantic[toolIndex]})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Score == candidates[j].Score {
			return candidates[i].Tool.ID < candidates[j].Tool.ID
		}
		return candidates[i].Score > candidates[j].Score
	})
	if len(candidates) > r.cfg.CandidateTopK {
		candidates = candidates[:r.cfg.CandidateTopK]
	}
	for candidateIndex := range candidates {
		candidates[candidateIndex].Rank = candidateIndex + 1
	}
	selectLatency := time.Since(selectStarted)

	result := decide(candidates, r.cfg)
	if isTopicQuestion(request.Utterance) {
		switch result.Decision {
		case DecisionSelected:
			result.Decision = DecisionClarify
			result.Reason = "conceptual question should not execute a tool without confirmation"
			if len(result.Candidates) > 3 {
				result.Candidates = result.Candidates[:3]
			}
		case DecisionClarify:
			if result.Confidence < r.cfg.MinConfidence {
				result.Decision = DecisionNoTool
				result.Reason = "conceptual question is below the confidence threshold"
			}
		}
	}
	result.Trace = Trace{RegistryVersion: index.version, Domains: selectedDomains, DomainLatency: domainLatency, SelectLatency: selectLatency, TotalLatency: time.Since(started), UsedEmbeddings: usedEmbeddings, UsedReranker: usedReranker}
	setStageAttrs(selectSpan, attribute.Bool("router.used_reranker", usedReranker), attribute.Bool("router.used_embeddings", usedEmbeddings))
	annotateResult(selectSpan, result)
	finishSpan(selectSpan, nil)
	r.finishDecide(ctx, result)
	return result, nil
}

func (r *Router) finishDecide(ctx context.Context, result RouteResult) {
	_, decideSpan := r.startStage(ctx, spanDecide)
	annotateResult(decideSpan, result)
	finishSpan(decideSpan, nil)
}

// indexScores holds how well one query matches every domain and tool.
type indexScores struct {
	domains, tools            []float64
	toolLexical, toolSemantic []float64
}

func (r *Router) scoreIndex(index *compiledIndex, query string, vector []float32) indexScores {
	lexicalWeight, semanticWeight := r.weights(vector != nil)
	scores := indexScores{toolLexical: index.toolLexical.scores(query), toolSemantic: make([]float64, len(index.tools))}
	domainSemantic := make([]float64, len(index.domains))
	if vector != nil {
		for i, domain := range index.domainVectors {
			domainSemantic[i] = cosine01(vector, domain, r.cfg.CosineFloor, r.cfg.CosineCeiling)
		}
		for i, tool := range index.toolVectors {
			scores.toolSemantic[i] = cosine01(vector, tool, r.cfg.CosineFloor, r.cfg.CosineCeiling)
		}
	}
	scores.domains = fuse(index.domainLexical.scores(query), domainSemantic, lexicalWeight, semanticWeight)
	scores.tools = fuse(scores.toolLexical, scores.toolSemantic, lexicalWeight, semanticWeight)
	return scores
}

// withContext lets conversation context raise tool scores up to contextLimit.
func (r *Router) withContext(own, both indexScores) indexScores {
	result := own
	result.tools = make([]float64, len(own.tools))
	for i, score := range own.tools {
		result.tools[i] = math.Min(math.Max(score, both.tools[i]), r.contextLimit(own, i))
	}
	return result
}

// contextLimit is the highest score a tool may reach once context is involved.
// Context alone must never run a tool: one that the utterance itself does not
// support with MinConfidence stays just below it, so the router asks at most.
// Without a matching word, or a score in the ask band, it is not raised at all,
// because a question after "thanks" is silly.
func (r *Router) contextLimit(own indexScores, tool int) float64 {
	score := own.tools[tool]
	switch {
	case score >= r.cfg.MinConfidence:
		return 1
	case own.toolLexical[tool] > 0 || score >= r.cfg.MinClarify:
		return math.Nextafter(r.cfg.MinConfidence, 0)
	default:
		return score
	}
}

// vectorAt returns nil when there are no embeddings.
func vectorAt(vectors [][]float32, index int) []float32 {
	if index >= len(vectors) {
		return nil
	}
	return vectors[index]
}

// embedQueries returns one vector per query, or none without embeddings.
func (r *Router) embedQueries(ctx context.Context, index *compiledIndex, queries []string) ([][]float32, error) {
	if r.embedder == nil || len(index.domainVectors) == 0 {
		return nil, nil
	}
	embed := func() (any, error) {
		vectors, err := r.embedder.Embed(ctx, queries)
		if err != nil {
			return nil, fmt.Errorf("embed query: %w", err)
		}
		if len(vectors) != len(queries) {
			return nil, fmt.Errorf("embedder returned %d vectors for %d queries", len(vectors), len(queries))
		}
		return vectors, nil
	}
	// The prefix keeps a query apart from the keys that Refresh uses.
	val, err, _ := r.sf.Do(fmt.Sprintf("query:%q", queries), embed)
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		// Another caller with the same text gave up, for example a partial
		// transcript that its final version replaced.
		val, err = embed()
	}
	if err != nil {
		return nil, err
	}
	return val.([][]float32), nil
}

// embedBatch resolves embeddings for a list of documents.
// It checks the in-memory cache to skip already computed documents,
// batches the misses, requests their embeddings from the embedder,
// and saves the results back to the cache.
func (r *Router) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	r.cacheMu.Lock()
	results := make([][]float32, len(texts))
	var misses []string
	var missIndices []int
	for idx, text := range texts {
		if vec, found := r.embedCache[text]; found {
			results[idx] = vec
		} else {
			misses = append(misses, text)
			missIndices = append(missIndices, idx)
		}
	}
	r.cacheMu.Unlock()

	log.Printf("[Embedding Cache] Batch requested: total=%d, hits=%d, misses=%d", len(texts), len(texts)-len(misses), len(misses))

	if len(misses) > 0 {
		vectors, err := r.embedder.Embed(ctx, misses)
		if err != nil {
			return nil, err
		}
		if len(vectors) != len(misses) {
			return nil, fmt.Errorf("embedder returned unexpected vector count: expected %d, got %d", len(misses), len(vectors))
		}
		r.cacheMu.Lock()
		for idx, vec := range vectors {
			originalIdx := missIndices[idx]
			results[originalIdx] = vec
			r.embedCache[misses[idx]] = vec
		}
		r.cacheMu.Unlock()
		r.saveEmbeddingCache()
	}
	return results, nil
}

func (r *Router) loadEmbeddingCache() {
	if r.cfg.EmbeddingCachePath == "" {
		return
	}
	data, err := os.ReadFile(r.cfg.EmbeddingCachePath)
	if err != nil {
		return
	}
	var loaded map[string][]float32
	if err := json.Unmarshal(data, &loaded); err == nil {
		r.cacheMu.Lock()
		for k, v := range loaded {
			r.embedCache[k] = v
		}
		r.cacheMu.Unlock()
		log.Printf("[Embedding Cache] Loaded %d vectors from %s", len(loaded), r.cfg.EmbeddingCachePath)
	}
}

func (r *Router) saveEmbeddingCache() {
	if r.cfg.EmbeddingCachePath == "" {
		return
	}
	r.cacheMu.Lock()
	data, err := json.Marshal(r.embedCache)
	r.cacheMu.Unlock()
	if err != nil {
		return
	}
	_ = os.WriteFile(r.cfg.EmbeddingCachePath, data, 0o600)
}

func (r *Router) weights(semantic bool) (float64, float64) {
	if !semantic {
		return 1, 0
	}
	total := r.cfg.LexicalWeight + r.cfg.SemanticWeight
	return r.cfg.LexicalWeight / total, r.cfg.SemanticWeight / total
}

func (r *Router) selectDomains(index *compiledIndex, ranks []int, toolScores []float64) ([]string, map[int]struct{}) {
	domains, allowed := make([]string, 0, r.cfg.DomainTopK), make(map[int]struct{})
	for _, rank := range ranks {
		if len(domains) >= r.cfg.DomainTopK || len(allowed) >= r.cfg.MaxDomainTools {
			break
		}
		domain := index.domains[rank]
		domains = append(domains, domain)
		toolIndices := append([]int(nil), index.domainTools[domain]...)
		sort.SliceStable(toolIndices, func(i, j int) bool {
			if toolScores[toolIndices[i]] == toolScores[toolIndices[j]] {
				return index.tools[toolIndices[i]].ID < index.tools[toolIndices[j]].ID
			}
			return toolScores[toolIndices[i]] > toolScores[toolIndices[j]]
		})
		for _, toolIndex := range toolIndices {
			if len(allowed) >= r.cfg.MaxDomainTools {
				break
			}
			allowed[toolIndex] = struct{}{}
		}
	}
	return domains, allowed
}

func fuse(lexical, semantic []float64, lexicalWeight, semanticWeight float64) []float64 {
	result := make([]float64, len(lexical))
	for index := range result {
		result[index] = lexicalWeight * lexical[index]
		if index < len(semantic) {
			result[index] += semanticWeight * semantic[index]
		}
	}
	return result
}

func decide(candidates []Candidate, cfg Config) RouteResult {
	if len(candidates) == 0 {
		return RouteResult{Decision: DecisionNoTool, Reason: "no tools in selected domains"}
	}
	confidence, margin := candidates[0].Score, candidates[0].Score
	if len(candidates) > 1 {
		margin -= candidates[1].Score
	}
	result := RouteResult{Confidence: confidence, Margin: margin, Candidates: candidates}
	switch {
	case confidence < cfg.MinClarify:
		result.Decision, result.Reason = DecisionNoTool, "top candidate is below the clarify threshold"
	case confidence < cfg.MinConfidence:
		if len(result.Candidates) > 3 {
			result.Candidates = result.Candidates[:3]
		}
		result.Decision, result.Reason = DecisionClarify, "top candidate is below the confidence threshold"
	case margin < cfg.MinMargin:
		if len(result.Candidates) > 3 {
			result.Candidates = result.Candidates[:3]
		}
		result.Decision, result.Reason = DecisionClarify, "top candidates are too close to choose safely"
	default:
		result.Decision, result.Reason = DecisionSelected, "top candidate passed confidence and margin thresholds"
	}
	return result
}

var topicQuestionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^why\s+(?:is|are|do|does|did|would|could|should)\b`),
	regexp.MustCompile(`(?i)^(?:what(?:'s|s)?\s+(?:is|are)|what(?:'s|s))\s+an?\b`),
	regexp.MustCompile(`(?i)^how\s+(?:does\b|do\b.*\bwork(?:s|ing)?(?:\b|$))`),
	regexp.MustCompile(`(?i)^explain\b`),
	regexp.MustCompile(`(?i)^(?:is|are)\b.*\bbetter\s+(?:than|to)\b`),
}

func isTopicQuestion(utterance string) bool {
	trimmed := strings.ReplaceAll(strings.TrimSpace(utterance), "’", "'")
	for _, re := range topicQuestionPatterns {
		if re.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func cosine01(left, right []float32, floor, ceiling float64) float64 {
	if len(left) == 0 || len(left) != len(right) {
		return 0
	}
	var dot, leftNorm, rightNorm float64
	for index := range left {
		dot += float64(left[index] * right[index])
		leftNorm += float64(left[index] * left[index])
		rightNorm += float64(right[index] * right[index])
	}
	if leftNorm == 0 || rightNorm == 0 {
		return 0
	}
	cosine := dot / math.Sqrt(leftNorm*rightNorm)
	if ceiling <= floor {
		return math.Max(0, math.Min(1, cosine))
	}
	// Shift and rescale [floor, ceiling] -> [0, 1] (default [0.40, 0.75] for
	// nomic-embed-text) so orthogonal (0.0) and unrelated pairs land near 0.
	return math.Max(0, math.Min(1, (cosine-floor)/(ceiling-floor)))
}

func buildToolDocument(tool Tool, domain string, identityRepeat int) string {
	identity := strings.TrimSpace(splitIdentifier(tool.Name) + " " + splitIdentifier(domain))
	if identityRepeat < 1 {
		identityRepeat = 1
	}
	parts := make([]string, 0, identityRepeat+1)
	for range identityRepeat {
		if identity != "" {
			parts = append(parts, identity)
		}
	}
	if tool.Description != "" {
		parts = append(parts, tool.Description)
	}
	return strings.Join(parts, " ")
}

func splitIdentifier(value string) string {
	if value == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(value) + 8)
	var prev rune
	for i, r := range value {
		switch r {
		case '_', '-', '.':
			b.WriteByte(' ')
		default:
			if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
		}
		prev = r
	}
	return b.String()
}

func topTwoScores(scores []float64) (int, float64, float64) {
	bestIdx := -1
	best := 0.0
	second := 0.0
	for idx, score := range scores {
		if bestIdx == -1 || score > best {
			if bestIdx != -1 {
				second = best
			}
			best = score
			bestIdx = idx
		} else if score > second {
			second = score
		}
	}
	return bestIdx, best, second
}

var intentSplitRe = regexp.MustCompile(
	`(?i)\s*,?\s+(?:and(?:\s+also)?|also|then|after\s+that|while\s+you(?:'re|\s+are)\s+at\s+it)\s+`,
)

var nonClauseStarters = map[string]struct{}{
	"a": {}, "all": {}, "an": {}, "any": {}, "both": {}, "each": {}, "every": {},
	"her": {}, "his": {}, "its": {}, "my": {}, "our": {}, "some": {}, "that": {},
	"the": {}, "their": {}, "these": {}, "this": {}, "those": {}, "your": {},
	"about": {}, "at": {}, "by": {}, "for": {}, "from": {}, "in": {}, "into": {},
	"of": {}, "on": {}, "to": {}, "with": {},
}

func splitIntents(query string) []string {
	fragments, _ := splitIntentsWithKind(query)
	return fragments
}

func splitIntentsWithKind(query string) ([]string, bool) {
	query = strings.TrimSpace(query)
	if len(query) > maxSplitBytes {
		return []string{query}, false
	}
	matches := intentSplitRe.FindAllStringIndex(query, -1)
	if len(matches) == 0 {
		return []string{query}, false
	}

	var out []string
	last := 0
	usedBareAnd := false
	for _, m := range matches {
		start, end := m[0], m[1]
		sep := strings.ToLower(strings.TrimSpace(strings.TrimLeft(query[start:end], ", ")))
		isBareAnd := sep == "and"

		// Never split inside quotation marks.
		if insideQuotes(query, start) {
			continue
		}

		// Guard: if the text immediately following the separator starts with a
		// digit, treat the connector as part of the same clause (e.g. "add 3
		// and also 5 to the list" should NOT be split).
		after := strings.TrimSpace(query[end:])
		if len(after) > 0 && after[0] >= '0' && after[0] <= '9' {
			continue
		}

		fragment := strings.TrimSpace(query[last:start])
		if isBareAnd && !looksLikeAndClauseSplit(fragment, after) {
			continue
		}

		last = end
		if isBareAnd {
			usedBareAnd = true
		}
		if fragment != "" {
			out = append(out, fragment)
		}
	}

	final := strings.TrimSpace(query[last:])
	if final != "" {
		out = append(out, final)
	}

	if len(out) == 0 {
		return []string{query}, false
	}
	return out, usedBareAnd
}

func insideQuotes(s string, pos int) bool {
	inDouble := false
	for _, char := range s[:pos] {
		switch char {
		case '"':
			inDouble = !inDouble
		case '“':
			inDouble = true
		case '”':
			inDouble = false
		}
	}
	return inDouble
}

func looksLikeAndClauseSplit(left, right string) bool {
	leftTokens := tokenize(left)
	rightTokens := tokenize(right)
	// Require at least two content words on each side so noun pairs such as
	// "Trinidad and Tobago" or "cats and dogs" stay together.
	if len(leftTokens) < 2 || len(rightTokens) < 2 {
		return false
	}
	// Do not split "between X and Y" or comma-separated lists like "A, B and C".
	lowerLeft := strings.ToLower(left)
	if strings.Contains(lowerLeft, "between ") || strings.Contains(left, ",") {
		return false
	}
	// Do not split when the right side begins with a determiner or preposition
	// (e.g. "the cache are both back up", "in Bengaluru").
	fields := strings.Fields(strings.ToLower(right))
	if len(fields) > 0 {
		first := strings.Trim(fields[0], `"'.,?!:;`)
		if _, blocked := nonClauseStarters[first]; blocked {
			return false
		}
	}
	return true
}

func allRequestsSelected(results []RouteResult) bool {
	if len(results) < 2 {
		return false
	}
	for _, res := range results {
		if res.Decision != DecisionSelected || len(res.Candidates) == 0 {
			return false
		}
	}
	return true
}

func mergeRouteResults(results []RouteResult) RouteResult {
	var selected []RouteResult
	var clarifying []RouteResult
	var noTool []RouteResult

	for _, res := range results {
		switch res.Decision {
		case DecisionSelected:
			selected = append(selected, res)
		case DecisionClarify:
			clarifying = append(clarifying, res)
		default:
			noTool = append(noTool, res)
		}
	}

	var merged RouteResult
	var mergedCandidates []Candidate
	var reasons []string

	if len(selected) > 0 {
		merged.Decision = DecisionSelected
		// Collect only the TOP candidate (Rank 1) from each successful fragment to avoid flooding
		for _, res := range selected {
			if len(res.Candidates) > 0 {
				mergedCandidates = append(mergedCandidates, res.Candidates[0])
			}
			reasons = append(reasons, res.Reason)
		}
		// Keep the spoken order: "create the file, then email it" must not run
		// backwards because the second request matches better.
		scores := make([]float64, len(mergedCandidates))
		for i := range mergedCandidates {
			mergedCandidates[i].Rank = i + 1
			scores[i] = mergedCandidates[i].Score
		}
		merged.Candidates = mergedCandidates
		merged.Reason = "multi-intent: " + strings.Join(reasons, "; ")
		_, best, second := topTwoScores(scores)
		merged.Confidence, merged.Margin = best, best-second
	} else if len(clarifying) > 0 {
		merged.Decision = DecisionClarify
		for _, res := range clarifying {
			reasons = append(reasons, res.Reason)
		}
		mergedCandidates = topOfEach(clarifying, 3)
		merged.Candidates = mergedCandidates
		merged.Reason = "multi-intent clarification: " + strings.Join(reasons, "; ")
		if len(mergedCandidates) > 0 {
			merged.Confidence = mergedCandidates[0].Score
		}
	} else {
		merged.Decision = DecisionNoTool
		for _, res := range noTool {
			reasons = append(reasons, res.Reason)
		}
		merged.Reason = "multi-intent no tool: " + strings.Join(reasons, "; ")
	}

	// Merge traces
	var totalLatency time.Duration
	var domainLatency time.Duration
	var selectLatency time.Duration
	var usedEmbeddings bool
	var usedReranker bool
	var registryVersion uint64

	for _, res := range results {
		totalLatency += res.Trace.TotalLatency
		domainLatency += res.Trace.DomainLatency
		selectLatency += res.Trace.SelectLatency
		if res.Trace.UsedEmbeddings {
			usedEmbeddings = true
		}
		if res.Trace.UsedReranker {
			usedReranker = true
		}
		registryVersion = res.Trace.RegistryVersion
	}

	merged.Trace = Trace{
		RegistryVersion: registryVersion,
		TotalLatency:    totalLatency,
		DomainLatency:   domainLatency,
		SelectLatency:   selectLatency,
		UsedEmbeddings:  usedEmbeddings,
		UsedReranker:    usedReranker,
	}

	return merged
}

// topOfEach picks up to limit different tools: the best one of every result,
// then the second best ones, and so on, so that each request is represented.
func topOfEach(results []RouteResult, limit int) []Candidate {
	var picked []Candidate
	seen := make(map[string]bool)
	for rank := 0; ; rank++ {
		more := false
		for _, result := range results {
			if rank >= len(result.Candidates) {
				continue
			}
			more = true
			candidate := result.Candidates[rank]
			if seen[candidate.Tool.ID] {
				continue
			}
			if len(picked) == limit {
				return picked
			}
			seen[candidate.Tool.ID] = true
			candidate.Rank = len(picked) + 1
			picked = append(picked, candidate)
		}
		if !more {
			return picked
		}
	}
}

func normalizeCacheKey(query, context string) string {
	q := strings.ToLower(strings.TrimSpace(query))
	c := strings.ToLower(strings.TrimSpace(context))
	return fmt.Sprintf("%d:%s::%d:%s", len(q), q, len(c), c)
}

func (r *Router) lookupRouteCache(query, context string) (RouteResult, bool) {
	r.mu.RLock()
	index := r.index
	r.mu.RUnlock()

	r.routeCacheMu.RLock()
	defer r.routeCacheMu.RUnlock()

	key := normalizeCacheKey(query, context)
	entry, found := r.routeCache[key]
	// A result from an older index may name a tool that has since been removed.
	if !found || time.Now().After(entry.expiresAt) || index == nil || entry.result.Trace.RegistryVersion != index.version {
		return RouteResult{}, false
	}
	return entry.result, true
}

func (r *Router) clearRouteCache() {
	r.routeCacheMu.Lock()
	clear(r.routeCache)
	r.routeCacheMu.Unlock()
}

func (r *Router) writeRouteCache(query, context string, result RouteResult, ttl time.Duration) {
	r.routeCacheMu.Lock()
	defer r.routeCacheMu.Unlock()

	// Simple eviction if cache gets too large
	if len(r.routeCache) >= 1000 {
		now := time.Now()
		evicted := false
		for k, v := range r.routeCache {
			if now.After(v.expiresAt) {
				delete(r.routeCache, k)
				evicted = true
			}
		}
		// If no expired entries were found, evict one pseudo-random entry to enforce cap
		if !evicted && len(r.routeCache) >= 1000 {
			for k := range r.routeCache {
				delete(r.routeCache, k)
				break
			}
		}
	}

	key := normalizeCacheKey(query, context)
	r.routeCache[key] = routeCacheEntry{
		result:    result,
		expiresAt: time.Now().Add(ttl),
	}
}
