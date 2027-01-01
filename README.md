# MCP Dynamic Router

<div align="center">
  <img src="assets/banner.jpg" alt="MCP Dynamic Router Banner" width="800px" style="border-radius: 8px; margin-bottom: 20px;" />
</div>

<p align="center">
  <a href="https://github.com/Kavin-bm/Mcp-Dynamic-Router/actions"><img src="https://github.com/Kavin-bm/Mcp-Dynamic-Router/actions/workflows/ci.yml/badge.svg" alt="CI Status"></a>
  <a href="https://goreportcard.com/report/github.com/Kavin-bm/Mcp-Dynamic-Router"><img src="https://goreportcard.com/badge/github.com/Kavin-bm/Mcp-Dynamic-Router" alt="Go Report Card"></a>
  <a href="https://pkg.go.dev/github.com/kavin-bm/mcp-dynamic-router"><img src="https://pkg.go.dev/badge/github.com/kavin-bm/mcp-dynamic-router.svg" alt="Go Reference"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/Kavin-bm/Mcp-Dynamic-Router.svg" alt="License"></a>
</p>

The router sits between an agent and many MCP servers. It keeps the full tool registry in its own index and, on each utterance, returns a short candidate list plus one of three decisions: `selected`, `clarify`, or `no_tool`. Agents and voice pipelines can use it as an HTTP sidecar (`routerd`) or as a Go library.

Putting every tool schema into the model prompt gets expensive and noisy as the registry grows. This project retrieves first, then exposes only the shortlist (`CandidateTopK`, default 5).

## Architecture

```mermaid
graph TD
    User([Utterance or ASR partial]) --> API["routerd: /v1/route or /v1/stream"]
    API --> Cache[Route cache]
    Cache -->|miss| Split[Intent split]
    Split --> Fast[BM25 fast-path]
    Fast -->|score below threshold| Domain[Domain filter]
    Domain --> Select[Tool shortlist and optional rerank]
    Select --> Decide{Decide}
    Fast -->|score at or above BM25FastPath| Decide
    Decide -->|selected| Execute["/v1/execute validates arguments and proxies the MCP call"]
    Decide -->|clarify or no_tool| Agent[Caller asks or does nothing]
    Execute --> Downstream[Downstream MCP servers: streamable HTTP or stdio]
```

One `Route` call does the following:

1. **Cache lookup.** Identical utterance and context pairs reuse a recent result while `RouteCacheTTL` is positive (default 30s). `no_tool` results are not cached.
2. **Intent split.** Connectors such as "and also" or "then" fan out into parallel single-intent routes, and the results are merged in spoken order. A plain "and" only splits when both parts are requests, so "Trinidad and Tobago" stays whole.
3. **BM25 fast-path.** Lexical scores run from 0 to 1 and say how much of the sentence a tool explains. If the best one is at least `BM25FastPath` (default 0.75) and clearly ahead, the router returns that tool and skips embeddings and the reranker.
4. **Domain filter.** Tools are grouped by domain. Lexical scores, and embeddings when an `Embedder` is configured, pick the top `DomainTopK` domains (default 2), capped at `MaxDomainTools` (default 20).
5. **Tool shortlist.** Lexical and semantic scores are fused. An optional `Reranker` rescores that shortlist. The list is cut to `CandidateTopK`.
6. **Decision.** `selected` when confidence is at least `MinConfidence` (default 0.34) and the gap between the top two scores is at least `MinMargin` (default 0.10). `clarify`, with up to three candidates, when confidence is only between `MinClarify` (default 0.26) and `MinConfidence`, or when the top two are too close. `no_tool` below that. Conversation context can decide between tools the utterance supports, but never runs a tool on its own.

`RouteResult.Trace` is always filled in. It records registry version, selected domains, stage latencies, and whether embeddings or the reranker ran. That struct is separate from OpenTelemetry, which is off unless you enable it.

If the embedder or reranker errors on a query, routing continues on the scores it already has. If it cannot embed the tool descriptions, the index is built from words only, a warning is logged, and embeddings are tried again every 30 seconds.

Stream RAG (`POST /v1/stream`) routes ASR partials through the same engine. A tool becomes `stable` after `StableUpdates` identical winners (default 2). Only tools marked `read_only` may be prefetched. Mutating tools are not called speculatively.

`routerd` watches `mcp.toml` and swaps server connections when the file parses. A broken edit does not drop the working set. Tools of a server you remove are no longer routed to.

## Install

Prebuilt binaries, container images, and `@latest` module installs will be available starting from the next release.

- **Download:** grab the archive for macOS, Linux, or Windows (`amd64`/`arm64`) from [GitHub Releases](https://github.com/Kavin-bm/Mcp-Dynamic-Router/releases) (includes `routerd` and `mock-servers` so you can run the Quickstart without Go).
- **Docker:** `docker pull ghcr.io/kavin-bm/mcp-dynamic-router:latest`
- **Go:**

```bash
go install github.com/kavin-bm/mcp-dynamic-router/cmd/routerd@latest
```

## Quickstart

The mock servers need no external MCP processes.

```bash
go run ./cmd/mock-servers
```

That listens on `:8091` (weather) and `:8092` (calculator) and writes `mcp-mock.toml`. In another terminal:

```bash
go run ./cmd/routerd -mcp mcp-mock.toml
```

`routerd` listens on `127.0.0.1:8090`. Route an utterance:

```bash
curl -s -X POST http://127.0.0.1:8090/v1/route \
  -H "Content-Type: application/json" \
  -d '{"utterance": "What is the weather in New York?", "final": true}'
```

The JSON body includes `decision`, `confidence`, `margin`, `candidates`, `reason`, and `trace`. Execute a selected tool by id. Arguments are checked against the tool schema before the call is proxied:

```bash
curl -s -X POST http://127.0.0.1:8090/v1/execute \
  -H "Content-Type: application/json" \
  -d '{"tool_id": "weather-service.forecast", "arguments": {"location": "New York"}}'
```

## Use it from Go

```go
package main

import (
    "context"
    "fmt"

    dynamicrouter "github.com/kavin-bm/mcp-dynamic-router"
    "github.com/kavin-bm/mcp-dynamic-router/router"
)

func main() {
    ctx := context.Background()
    app := dynamicrouter.NewBuilder().
        WithMCPConfigPath("mcp.toml").
        Build()
    defer app.Close()

    if _, err := app.Start(ctx); err != nil {
        panic(err)
    }

    result, err := app.Route(ctx, router.RouteRequest{
        Utterance: "What is the weather in Bengaluru?",
        Final:     true,
    })
    if err != nil {
        panic(err)
    }
    fmt.Printf("decision=%s confidence=%.3f margin=%.3f\n", result.Decision, result.Confidence, result.Margin)
    if len(result.Candidates) > 0 {
        fmt.Println(result.Candidates[0].Tool.ID)
    }
}
```

`NewBuilder` setters cover the routing thresholds (`WithMinConfidence`, `WithMinMargin`, `WithBM25FastPath`, `WithLexicalWeight`, `WithSemanticWeight`, `WithRerankerWeight`, `WithMaxDomainTools`), plus `WithEmbedder`, `WithReranker`, `WithEmbeddingCachePath`, and `WithTracing`.

## Configuration

`mcp.toml` lists downstream servers. HTTP and stdio transports are both supported:

```toml
[elicitation]
enabled = false
auto_accept = false
timeout = 30

[[servers]]
name = "weather-service"
transport = "streamable-http"
url = "http://127.0.0.1:8091/mcp"

[[servers]]
name = "local-fetch"
transport = "stdio"
command = "uvx"
args = ["mcp-server-fetch"]
```

Routing thresholds are Go config, not TOML. Defaults live in `router.DefaultConfig`.

| Field | Default | Role |
|---|---|---|
| `BM25FastPath` | 0.75 | Lexical score, from 0 to 1, that skips embeddings and reranking. Negative disables the stage. |
| `DomainTopK` | 2 | Domains kept after stage 1. |
| `MaxDomainTools` | 20 | Tools allowed out of those domains before the final cut. |
| `CandidateTopK` | 5 | Candidates returned to the caller. |
| `LexicalWeight` / `SemanticWeight` | 0.40 / 0.60 | Fusion weights when embeddings ran. |
| `RerankerWeight` | 0.65 | Blend of the reranker score into the fused score. |
| `MinConfidence` | 0.34 | Below this, no tool is selected. |
| `MinClarify` | 0.26 | Between this and `MinConfidence`, the decision is `clarify`. Below it, `no_tool`. |
| `MinMargin` | 0.10 | Below this gap, the decision is `clarify`. |
| `CosineFloor` / `CosineCeiling` | 0.40 / 0.75 | Cosine similarity that counts as 0 and as 1. The defaults fit `nomic-embed-text`; measure them for another model. |
| `RouteCacheTTL` | 30s | How long a non-abstaining result is reused. |
| `TracingEnabled` | false | Emit OpenTelemetry spans. See below. |

## How accurate is it?

A wrong action is worse than a question, so the defaults prefer `clarify` and `no_tool` over a guess. This is the result on 180 sentences that were kept out of the repository until the router was finished, and run once:

| | Words only, old scoring | Words only, now | `nomic-embed-text`, old scoring | `nomic-embed-text`, now |
|---|---|---|---|---|
| **Wrong tool selected** | 101 | **18** | 85 | **16** |
| Right tool selected | 40 | 22 | 40 | 25 |
| Asks, right tool among the candidates | 5 | 21 | 9 | 48 |
| Asks, right tool not among them | 22 | 33 | 37 | 34 |
| Does nothing | 12 | 86 | 9 | 57 |

Of the 180, 100 need one tool, 25 could mean several, and 55 need none. The tools are 79 real ones from 13 public MCP servers, with their own descriptions.

**What that means for you**

- **Use an embedding model.** On the 100 sentences that need a tool, the right one is selected or offered in 60 cases with `nomic-embed-text` and in 35 with words only: `routerd -ollama http://127.0.0.1:11434 -embedding-model nomic-embed-text`. Words only takes microseconds, an embedding about 12 ms on an M-series Mac.
- **Long requests are often refused**, because every detail that no tool explains lowers the score.
- **Questions about a topic can still select a tool**, such as "what is inbox zero".
- **Other languages:** Hindi and Tamil words are kept whole, but there are no stop words for them. Chinese, Japanese and Thai are not split into words, so they need an embedding model.
- The sentences were written by an AI model for this test and are English. They are not recordings of real users.

Run it yourself, and please add your own tools and sentences:

```bash
go run ./cmd/router-eval -tools testdata/bench/tools.json -cases testdata/bench/exam.jsonl
go run ./cmd/router-eval -tools testdata/bench/tools.json -cases testdata/bench/exam.jsonl -ollama http://127.0.0.1:11434
```

`testdata/bench/practice.jsonl` is the half that was used for tuning (9 and 10 wrong), [SOURCES.md](testdata/bench/SOURCES.md) lists where the tools come from, and `testdata/cases.jsonl` is a small smoke test. CI runs the smoke test with `-strict` and limits wrong actions on the practice half with `-max-wrong`. Cases can be JSONL, JSON or YAML; an ambiguous case lists its `acceptable` tools.

## Tracing

Spans are off by default. `Route` results do not change when tracing is enabled. Nothing is exported until a `TracerProvider` is installed.

Enable it on the sidecar with either the flag or the environment variable:

```bash
go run ./cmd/routerd -tracing -mcp mcp.toml
MCP_ROUTER_TRACING=1 go run ./cmd/routerd -mcp mcp.toml
```

`MCP_ROUTER_TRACING` accepts `1`, `true`, `yes`, or `on`. In Go, `WithTracing(true)` or `Config.TracingEnabled` does the same thing. Library users who already have a global provider can set the flag and skip `telemetry.Setup`. `routerd` calls `telemetry.Setup` when tracing is on.

Exporter selection:

| Environment | Exporter |
|---|---|
| `OTEL_TRACES_EXPORTER=none` | Spans are created and dropped. |
| `OTEL_TRACES_EXPORTER=otlp`, or `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set | OTLP/HTTP. |
| otherwise | JSON spans on stdout, so `-tracing` is visible without a collector. |

`OTEL_SERVICE_NAME` overrides the default service name `mcp-dynamic-router`. Incoming W3C `traceparent` headers are extracted on `/v1/route` and `/v1/stream` when tracing is on, and those HTTP spans parent the router spans.

A single route that misses the cache and the fast-path looks like this:

```text
routerd.route
  router.route
    router.cache_lookup
    router.bm25_fast_path
    router.domain_filter
      router.embed_query          # only when an embedder runs
    router.tool_select
      router.rerank               # only when a reranker is configured
    router.decide
```

Multi-intent utterances add `router.intent_split`, one `router.fragment` per clause, and `router.merge`. A cache hit records `router.cache_lookup` with `router.cache_hit=true` and does not re-run later stages.

The root span and the select and decide spans carry:

| Attribute | Meaning |
|---|---|
| `router.candidate_count` | Candidates returned to the caller. |
| `router.top_score` | `RouteResult.Confidence`. |
| `router.second_score` | Score of the second candidate, when one exists. |
| `router.margin` | Gap between the top two scores. With one candidate this is the stored margin (the top score from `decide`, or 1 on the BM25 fast-path). |
| `router.decision` | `selected`, `clarify`, or `no_tool`. |

The utterance text is not an attribute. `router.utterance_chars` is. Domain spans add `router.domain_count`, `router.selected_domains`, and `router.domain_tool_count` (the pool before the top-k cut).

## HTTP API

`routerd` binds `127.0.0.1:8090` unless `-listen` is set.

It can run any tool it is connected to, so it limits who may ask:

- **Web pages are refused.** Without this, any site open in your browser could call your tools. To let a page of your own in, start `routerd` with `-allow-origin https://app.example.com` (comma-separated for several).
- **Other programs on the same computer need nothing.** `curl`, Python and Node agents work as before.
- **On a network, a token is required.** `routerd` does not start on an address other computers can reach unless `ROUTERD_TOKEN` is set. Every endpoint except `/healthz` then needs `Authorization: Bearer <token>`. This includes Docker, where `routerd` listens on `0.0.0.0` inside the container.
- **Other host names need the token too.** On a loopback address and without a token, requests must use `localhost`, `127.0.0.1` or `[::1]`. A container that calls `host.docker.internal` needs `ROUTERD_TOKEN`.

| Endpoint | Method | Purpose |
|---|---|---|
| `/healthz` | `GET` | Liveness. Returns registry version, tool count, and connected servers. |
| `/v1/route` | `POST` | Route one utterance. Body: `utterance`, optional `context`, `final`. |
| `/v1/stream` | `POST` | Stream RAG update. Body: `session_id`, `transcript`, optional `context`, `confidence`, `final`. |
| `/v1/execute` | `POST` | Validate arguments and call the tool. Body: `tool_id`, `arguments`. |
| `/v1/tools` | `GET` | Registry snapshot. |
| `/v1/servers` | `GET` | Connected server ids. |
| `/metrics` | `GET` | Prometheus text: request counters, decision counters, sessions, tools, servers. |

## Examples

Runnable integrations live in [`examples/`](examples):

- [Gemini Live (Python)](examples/gemini/gemini_live.py)
- [LiveKit Agents (Python)](examples/livekit/livekit_agent.py)
- [Pipecat (Python)](examples/pipecat/pipecat_router.py)
- [OpenAI Realtime (Python)](examples/openai_realtime/openai_realtime_session.py)
- [Gemini function calling (Go)](examples/gemini_go/main.go)
- [Custom embedder and reranker (Go)](examples/go_custom_llm/main.go)
- [HTTP gateway (Go)](examples/go_http_server/main.go)

## Tool descriptions

Routing quality follows the text in each tool description. Audit a registry locally or in CI:

```bash
go run ./cmd/router-audit -tools testdata/tools.json -minimum 90
```

A description the auditor accepts has `Domain`, `Purpose`, `Invoke when`, `Parameters`, `Limitations`, and `Example` sections, and each schema property has a type and a description.

## Docker

```bash
docker build -t mcp-dynamic-router .
export ROUTERD_TOKEN="$(openssl rand -hex 24)"
docker run -d -p 127.0.0.1:8090:8090 -e ROUTERD_TOKEN \
  -v "$(pwd)/mcp.toml:/etc/routerd/mcp.toml:ro" \
  mcp-dynamic-router \
  -listen 0.0.0.0:8090 -mcp /etc/routerd/mcp.toml
```

`docker-compose.yml` publishes the same port on this computer only, mounts your `mcp.toml`, and checks `/healthz`. Create that file first (`cp mcp.toml.example mcp.toml`), and put the token in a `.env` file next to it, which every `docker compose` command reads: `echo "ROUTERD_TOKEN=$(openssl rand -hex 24)" > .env`. Your agent sends the same token. Inside the container `127.0.0.1` is the container itself, so write `http://host.docker.internal:PORT/mcp` for a server on your computer. Pass `-tracing` or `MCP_ROUTER_TRACING=1` in the service command when you want spans. Set `OTEL_EXPORTER_OTLP_ENDPOINT` when a collector is available; otherwise traces are written to the container stdout.

## Development

CI (`.github/workflows/ci.yml`) runs:

```bash
go build ./...
go vet ./...
go test -race ./...
go run ./cmd/router-audit
go run ./cmd/router-eval -strict
```

The lexical index benchmark is `go test -bench=. -benchmem ./router`.

## License

MIT. See [LICENSE](LICENSE).
