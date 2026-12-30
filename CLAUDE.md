# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**TAS LLM Router** is an enterprise-grade Web Application Firewall and intelligent router for Large Language Model APIs. It provides seamless access to multiple LLM providers (OpenAI, Anthropic, etc.) while maintaining enterprise security, compliance scanning, cost optimization, and comprehensive monitoring. Built with Go, it serves as the centralized LLM gateway for all TAS services.

## Data Models & Schema Reference

### Service-Specific Data Models
This service's data models are comprehensively documented in the centralized data models repository:

**Location**: `../aether-shared/data-models/tas-llm-router/`

#### Key Request/Response Models:
- **Request Format** (`request-format.md`) - ChatRequest structure with messages, model selection, and advanced parameters
- **Response Format** (`response-format.md`) - ChatResponse structure for streaming and non-streaming responses
- **Model Configurations** (`model-configurations.md`) - Supported LLM providers (GPT-4, Claude 3), routing strategies, and cost optimization

#### Cross-Service Integration:
- **Document Upload Flow** (`../aether-shared/data-models/cross-service/flows/document-upload.md`) - AI-powered document classification and analysis
- **Platform ERD** (`../aether-shared/data-models/cross-service/diagrams/platform-erd.md`) - Complete entity relationship diagram
- **Architecture Overview** (`../aether-shared/data-models/cross-service/diagrams/architecture-overview.md`) - LLM routing in system architecture

#### When to Reference Data Models:
1. Before adding new LLM providers or modifying routing logic
2. When implementing new request/response formats or advanced features
3. When debugging LLM integration issues or response parsing errors
4. When onboarding new developers to understand the routing architecture
5. Before modifying cost optimization or model selection algorithms

**Main Documentation Hub**: `../aether-shared/data-models/README.md` - Complete navigation for all 38 data model files

## Technology Stack

- **Language**: Go 1.21+
- **Framework**: Gin HTTP framework
- **Authentication**: Keycloak integration with JWT validation
- **Monitoring**: Prometheus metrics + Grafana dashboards
- **Configuration**: YAML config with environment variable overrides
- **Logging**: Structured JSON logging with configurable levels

## Key Features

### Core Routing Capabilities
- **Multi-Provider Support**: OpenAI, Anthropic (Claude), with extensible architecture
- **Intelligent Routing**: Cost-optimized, performance-based, round-robin, and specific provider routing
- **Zero Feature Loss**: Full native API compatibility with provider-specific features
- **Health Monitoring**: Automatic provider health checks with failover
- **Cost Estimation**: Real-time cost calculation and optimization

### Advanced LLM Features
- **Function Calling**: Full support for OpenAI function calling and Anthropic tool use
- **Vision Support**: Image analysis capabilities where supported
- **Streaming**: Real-time response streaming with Server-Sent Events (SSE)
- **Structured Output**: JSON schema validation (OpenAI)
- **Batch Processing**: Bulk request handling
- **Assistants API**: OpenAI Assistants integration

### Security & Compliance
- **PII Detection**: Automatic detection and redaction of sensitive information
- **Compliance Scanning**: GDPR, HIPAA compliance checks on requests and responses
- **Rate Limiting**: Per-tenant and per-user request throttling
- **Audit Logging**: Complete request/response tracking with compliance metadata
- **Content Filtering**: Prompt injection detection and output filtering

## Common Commands

```bash
# Build the application
make build

# Run tests
make test

# Run tests with coverage
make test-coverage

# Start development dependencies (Kafka, Redis, PostgreSQL)
make dev-services

# Build Docker image
make docker-build

# Run locally with default configuration
go run cmd/llm-router/main.go

# Run with custom configuration
go run cmd/llm-router/main.go --config configs/config.yaml
```

## API Endpoints

### OpenAI-compatible
- `POST /v1/chat/completions` - Chat completion endpoint (set `"stream": true` for SSE streaming)
- `POST /v1/completions` - Accepted for compatibility; delegates to chat (expects a `messages[]` body, not the legacy `prompt` shape)
- `POST /v1/embeddings` - Text embeddings (`client.embeddings.create`); routes to the embeddings-capable provider (OpenAI). Returns float vectors regardless of the requested `encoding_format`.
- `POST /v1/responses` - OpenAI **Responses API** (`client.responses.create`), the default surface in the current OpenAI SDK. Translated at the boundary (input items/string → messages, `output[]`/`output_text` ← response, typed `response.*` SSE events) and run through the same pipeline, so it can be cost-routed to any provider.
- `GET /v1/models` - List available models. **SDK-aware:** returns OpenAI `{object:"list", data:[…]}` by default, or Anthropic's `{data:[{type:"model",…}]}` shape (Anthropic-owned models only) when the caller sends `anthropic-version` (the Anthropic SDK).
- `GET /v1/models/{model}` - Retrieve a single model (also SDK-aware)

### Anthropic-compatible
- `POST /v1/messages` - Native Anthropic Messages API (top-level `system`, required `max_tokens`, `content` block arrays, native named-event SSE streaming). Translated at the boundary and run through the same pipeline, so a `/v1/messages` request can still be cost-routed to any provider.
- `POST /v1/messages/count_tokens` - Anthropic `client.messages.count_tokens()`; returns `{"input_tokens": N}` from the vendor's exact count endpoint (Anthropic provider). `max_tokens` not required.

> Note: there are **no** `/v1/openai/*` or `/v1/anthropic/*` raw passthrough routes — requests are parsed, scanned, routed, and re-serialized, never reverse-proxied verbatim.

### Pointing a stock SDK at the gateway (AIQG mode)

The customer-facing ingress authenticates on the **gateway token** (`tas_qg_live_*`). Two supported setups:

- **Design 1 (default): token in the SDK slot, vendor key in the vault.** The customer stores their provider (BYOK) key once in the encrypted vault (Plan #14), then points the SDK at the gateway using the gateway token as the `api_key`:
  ```python
  OpenAI(api_key="tas_qg_live_…", base_url="https://<gw>/v1")
  Anthropic(api_key="tas_qg_live_…", base_url="https://<gw>")
  ```
  The gateway lifts the token from `Authorization: Bearer` (OpenAI SDK) or `x-api-key` (Anthropic SDK) — recognized by the `tas_qg_live_` prefix — resolves the tenant, then injects the stored vendor key upstream (falling back to the TAS shared key only when the tenant allows it).
- **Design 2 (power users): vendor key in the SDK slot, identity in a header.** Send the real vendor key as `api_key` and set the gateway token via a custom header:
  ```python
  OpenAI(api_key="sk-…", base_url="https://<gw>/v1", default_headers={"TAS-Auth": "tas_qg_live_…"})
  ```

### Management
- `GET /health` - Health check endpoint
- `GET /metrics` - Prometheus metrics endpoint
- `GET /v1/providers` - Registered provider names, plus `details: [{name, kind, display_name, base_url}]` (Plan #23 R4; base_url has userinfo/query stripped). aiqg-dashboard-be reads it to validate provider names and probe BYOK keys
- `GET /v1/capabilities` - Per-provider capability matrix
- `GET /v1/pricing` - Versioned price list (model-fit.md §4.6, BE-9): `{object:"price_list", version, currency:"USD", unit:"per_1k_tokens", table_version, generated_at, models:[{provider, model, status: priced|free|unpriced, input_per_1k, output_per_1k, cache_read_per_1k?, cache_write_per_1k?, cache_write_1h_per_1k?}]}`. Rows are the served catalogue priced by the accounting's merged table (`clear.LookupPricing`: PROVIDERS_FILE/`providers.list` entries first, in-binary table second), so a declared 0/0 (Ollama) is `free`. `unpriced` rows carry `null` rates, never 0. `version` = `pl-` + first 16 hex of SHA-256 over a canonical sorted rendering of every row and the currency: identical across replicas and restarts, changes on any rate/model change; `generated_at`/`table_version` are not hashed. Also sent as the `ETag`. Cache rates only on the first-party `anthropic` provider. Not on the public Exact-path allowlist; aiqg-dashboard-be reads it in-cluster to stamp `pricing_version` on Lab ▸ Model selection

## Integration Points

- **Aether Backend**: AI-powered document analysis and classification
- **TAS Agent Builder**: LLM-powered agent creation and execution
- **AudiModal**: Document content analysis and PII detection
- **DeepLake API**: Context retrieval for RAG workflows
- **Keycloak**: Multi-tenant authentication and authorization
- **Kafka**: Async processing events and compliance logging

## Configuration

Configuration is managed via YAML files with environment variable overrides:

```yaml
server:
  port: 8085
  timeout: 300s

providers:
  openai:
    enabled: true
    api_key: ${OPENAI_API_KEY}
    models: [gpt-4, gpt-3.5-turbo]

  anthropic:
    enabled: true
    api_key: ${ANTHROPIC_API_KEY}
    models: [claude-3-opus, claude-3-sonnet]

routing:
  strategy: cost-optimized  # or: round-robin, performance, specific
  fallback_enabled: true
```

### Adding a vendor by configuration (Plan #23 track R)

Any vendor that speaks an OpenAI- or Anthropic-compatible API is a `providers.list` entry, no code:

```yaml
providers:
  list:
    - name: mistral                  # identity: metrics labels, billing, events, BYOK
      kind: openai                   # wire protocol (openai | anthropic): picks the client + allowed features
      display_name: Mistral
      base_url: https://api.mistral.ai/v1
      api_key_env: MISTRAL_API_KEY   # or api_key
      models:
        - name: mistral-large-latest
      pricing:                       # USD / 1K tokens. No entry = UNPRICED (never $0); 0/0 = genuinely free
        mistral-large-latest: {input_per_1k: 0.002, output_per_1k: 0.006}
      capabilities: {}               # prompt_caching, reasoning, betas, count_tokens, embeddings, batch, assistants
```

- **Name is identity, kind is protocol.** Code that asks "which vendor is this" uses the name; code that asks "may I send cache_control / thinking / anthropic-beta / count_tokens / embeddings" uses `providers.FeaturesOf(p)`, never a name comparison.
- A non-first-party `base_url` defaults to the conservative feature set (all extensions off); an unsupported extension is stripped and counted on `aiqg_param_dropped_total{vendor=<name>}`, never sent.
- The legacy `providers.openai` / `providers.anthropic` keys still work and resolve to entries named `openai` and `anthropic` with the first-party features. Duplicate names and unknown kinds fail startup.
- **In the cluster, a vendor is a ConfigMap edit (R6).** The image bakes `configs/config.yaml`, so the pods take extra providers from `PROVIDERS_FILE` instead: a YAML file holding only `list: [...]` (same entry schema), mounted from ConfigMap `llm-router-providers` (`k8s/configmap-providers.yaml`) at `/app/providers/providers.yaml` on both gateways. Entries are appended to `providers.list` after the main file and before env overrides (so `PROVIDER_REQUEST_TIMEOUT` applies). `openai`/`anthropic` are reserved; a duplicate name, a bad entry, unknown top-level keys, or a set-but-missing file fail startup naming the file and index. Read once at boot: `kubectl -n tas-llm-router rollout restart deploy/llm-router deploy/llm-router-aiqg` after an edit. Loader: `internal/config/providers_file.go`.
- Stock-SDK smoke test against any gateway and any model: `scripts/sdk-smoke/stock_sdk_smoke.py` (`GATEWAY_BASE_URL`, `GATEWAY_TOKEN`, `SDK_MODEL`; run with `uv run`). Every call is a real completion.
- **BYOK keys are bound to a provider name** (`internal/upstreamkey`): `With(ctx, name, key)` / `For(ctx, name)`. A provider only ever reads a key bound to its own name, and every path that calls a *different* provider (the caller's `fallback_config`, a failover-chain tier) re-resolves through `keyForFallback` (`internal/server/byok_fallback.go`): stored key for that provider → shared key if allowed → skip for BYOK-only. Never put an unbound key on a context.
- A served cross-provider fallback restamps the event's `vendor`/`model`/`credential_source` and adds `routed_vendor` + `fallback_from`; counted on `llm_router_provider_fallback_total{from,to,path,outcome}`.
- **Circuit-breaker steering is on the response event** (aether-shared `response-event.md` 1.7.0): `breaker_skips` lists every target a request was not sent to because its breaker was open (before any attempt, which `fallback_hops` cannot see), and `breaker_transitions` the opens/closes that request's own outcome caused. Both ride the response event because that is the only thing reaching `aiqg.event_metrics` with a tenant (the B4 vendor-switch feed reads them from `raw.data`). Fleet view: `llm_router_breaker_transitions_total{provider,granularity,to,scope}` plus a `Circuit breaker state changed` warn line. Code: `internal/routing/breaker_events.go`, `internal/server/breaker_events.go`; `breaker.Store.Record` reports the `Transition`, once fleet-wide (Redis `SET NX` on `:open`).
- **Content topic (Plan #24 1b):** `AIQG_CONTENT_TOPIC` + `AIQG_CONTENT_USE_CASE_PREFIXES` (e.g. `loc.`) publish the text of selected exchanges (system, last user message, output, labels) to `tas.aiqg.content.v1` for aiqg-dashboard-be's label worker. Hooked beside the judge in both the buffered and streaming paths (`internal/server/content_publish.go`); a sarama **AsyncProducer** behind a bounded buffer that drops and counts (`aiqg_content_publish_total{outcome="dropped_full"}`) rather than wait, so it adds no latency. Keyed by `response_event_id`. The request's labels reach handlers via `middleware.RequestLabelsFromContext` (the header itself is stripped before the vendor call). Schema: aether-shared `data-models/aiqg/content-message.md`. Carries `flow_id` (omitempty): the response event's effective flow, so the publish runs from the middleware's deferred emit (`middleware.OnEventEmitted`) once the linked tier is resolved.
- **Provider allowlist (Plan #24 2c, D8):** each provider entry may declare `hosting: {region, jurisdiction}` (ISO alpha-2 or `SELF`; built-in `openai`/`anthropic` are `US`). A resolved bundle's `providers` block (`resilience.ProviderPolicy`, allow/deny over vendor, jurisdiction, region, model) rides the request `Chain` beside tenant constraints, and `Router.Allowed(ctx, provider, model)` is consulted at every choice point: pin, strategy pick, selection candidates, affinity, chain tiers, request-level fallback. Endpoints in jurisdiction `CN` are refused unless an allow entry names `CN` explicitly, **with or without a bundle** (default-deny is the gateway's rule). Nothing permitted → `routing.ErrProviderNotAllowed`, HTTP 403 `provider_not_allowed`. Code: `internal/routing/provider_policy.go`.
- **Rule actions in an enforcing bundle (routing-decision.md step 8):** `block` refuses the request (422). `redact` masks what that rule matched, and only that (`gatekeeper.RedactFindings`, from the inbound scan's own findings; fails closed with 422 if a value cannot be replaced). `tokenize` replaces the match with a deterministic token `[kind:tk<16 hex>]` (keyed hash of tenant + value, `internal/tokenvault`) and turns it back into the value only in the response written to the caller (`restoreResponse`, `restoringEncoder` in `internal/server/tokenize.go`); the stream buffer, cache, judge, events and content topic keep the token. Needs `AIQG_TOKENIZE_KEY` (≥16 chars); `AIQG_TOKENIZE_VAULT_URL` + `AIQG_TOKENIZE_VAULT_API_KEY` add the Databunker vault (token → value, looked up by `login`). No key, or a vault that does not take the value: the value is masked instead, never sent raw (`llm_router_tokenized_values_total{outcome}`). The gateway-wide `GATEKEEPER_REDACT_ENABLED` switch is separate and unchanged.
- **Internal eval endpoint (Plan #24 1e):** `POST /internal/aiqg/eval/complete`, mounted only when `AIQG_DASHBOARD_INTERNAL_AUTH_TOKEN` is set; `Internal-Auth` must equal it (constant-time). The label worker's LLM judge calls go through it so they get the tenant's BYOK key (`resolveEvalKey`), spend on `aiqg_unbilled_spend_usd_total{path="label_judge"}` and a synthetic `gateway_eval` event parented on `parent_event_id`. Shares `completeEval` (`internal/server/judge.go`) with the sampled judge. 409 `vendor_excluded` (no vendor call) / `byok_skipped`, 502 `judge_call_failed`. Purposes: `label_judge` (needs `parent_event_id`), and the bake-off's `bakeoff_candidate` / `bakeoff_judge` (Plan #24 3b; need `run_id`, labelled `evidence_tier=bakeoff` + `bakeoff_run_id`, spend on `path="bakeoff"`). Optional `providers` (a `resilience.ProviderPolicy`) rides the request Chain so the 2c allowlist and the CN default-deny apply; nothing permitted → 403 `provider_not_allowed`, no vendor call. Code: `internal/server/eval_endpoint.go`. Not on any Exact-path public allowlist, but `gateway.aiqg.tas.scharber.com` is a Prefix `/` ingress, so it is reachable from the LAN with the token.

## Important Notes

- All LLM requests are scanned for PII and compliance violations before routing
- Cost optimization uses real-time pricing data and model performance metrics
- Provider failover is automatic with health check monitoring
- Streaming responses maintain full feature compatibility with native provider APIs
- Compliance logging is immutable and retained for 7 years
- Integration with shared TAS infrastructure via `tas-shared-network` Docker network
