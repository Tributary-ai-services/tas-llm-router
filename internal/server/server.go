package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"

	"github.com/Tributary-ai-services/Gatekeeper/pkg/pipeline"
	"github.com/Tributary-ai-services/Gatekeeper/pkg/scan"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/tributary-ai/llm-router-waf/internal/gatekeeper"
	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/registry"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/sdlctag"
	"github.com/tributary-ai/llm-router-waf/internal/security"
	"github.com/tributary-ai/llm-router-waf/internal/tokenvault"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
	"github.com/tributary-ai/llm-router-waf/internal/workflow"
	"github.com/tributary-ai/llm-router-waf/internal/workloadfx"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/affinity"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/cacheconfig"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/credentials"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/experiments"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/linkage"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/policy"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/promptcache"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/responsecache"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/semcache"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/toolcalls"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Server represents the HTTP server
type Server struct {
	// affinity keeps a conversation on the provider whose vendor prompt cache
	// is warm (routing-decision.md §5.5). Constructed always; the effective
	// on/off is decided per request from the tenant control folded over
	// affinityDefaultEnabled.
	affinity *affinity.Manager
	// affinityDefaultEnabled is the gateway-wide default (AIQG_AFFINITY_ENABLED)
	// a per-tenant control overrides. When no tenant control is set, this alone
	// decides whether affinity acts.
	affinityDefaultEnabled bool
	// routeRuleExec decides per request whether a matched route rule's
	// fallback.chain and limits apply (AIQG-134 rollout guard; fallback.go).
	routeRuleExec        routeRuleSwitch
	router               *routing.Router
	httpServer           *http.Server
	logger               *logrus.Logger
	config               *ServerConfig
	securityMiddleware   *middleware.SecurityMiddleware
	validationMiddleware *middleware.ValidationMiddleware
	gatekeeper           *gatekeeper.Client
	gatekeeperConfig     *gatekeeper.Config
	// extractionApplyDisabled is the global break-glass kill-switch for
	// active payload reduction (Plan #7 Phase 4). When true the gateway
	// never APPLIES a reduction — active bundles downgrade to shadow
	// measurement — without an image rebuild. Set from AIQG_EXTRACTION_APPLY_DISABLED.
	extractionApplyDisabled bool
	// tokenizer mints reversible tokens for `tokenize` rules (tokenize.go).
	// Nil when AIQG_TOKENIZE_KEY is unset: tokenize rules then mask.
	tokenizer     *tokenizer
	bypassManager *gatekeeper.BypassManager
	bypassHandler *gatekeeper.BypassHandler

	// AIQG ingress wire-up. aiqgMiddleware is nil when AIQG is disabled
	// in config, in which case completion handlers register unwrapped
	// and there is zero behavior change for existing traffic.
	aiqgMiddleware func(http.Handler) http.Handler
	// aiqgAuthOnly is the token check without the completion pipeline, for
	// read-only routes that must authenticate but are not completions (SEC-18).
	// Nil when AIQG is disabled.
	aiqgAuthOnly func(http.Handler) http.Handler
	aiqgEmitter  events.Emitter
	// judge runs the LLM-as-judge quality layer off the hot path. Nil when
	// judging is disabled.
	judge *judgeRunner
	// evalRunner serves POST /internal/aiqg/eval/complete (Plan #24 1e): the
	// label worker's judge calls, made through the gateway so they get BYOK,
	// spend metering and a synthetic eval event. Nil, with evalAuthToken
	// empty, leaves the route unmounted.
	evalRunner    *judgeRunner
	evalAuthToken string
	// content publishes selected exchanges' text to the content topic for
	// the label worker (Plan #24 1b). Nil when off.
	content *contentPublisher

	// promptCacheDefault is the gateway-wide default prompt-cache mode, parsed
	// once from config at construction so applyPromptCacheMode never re-parses
	// (and never re-warns) on the hot path. Empty means "no configured default"
	// → the built-in DefaultMode (passthrough).
	promptCacheDefault promptcache.Mode

	// Model registry (epic #2). Nil unless enabled; set via SetRegistry. The
	// admin registry endpoints read these.
	modelRegistry *registry.Registry
	modelRegSync  *registry.SyncEngine
	regSyncMu     sync.Mutex
	regSyncLast   time.Time // last manual /v1/registry/sync, for rate limiting

	// respCache is the C1 exact-match response cache (docs/AIQG-CACHING.md).
	// Nil when disabled — every cache branch is a no-op in that case.
	respCache    responsecache.Cache
	respCacheCfg responsecache.Config

	// sdlcTagger is SDLC mode A. Nil when off, which is the default.
	sdlcTagger *sdlctag.Tagger
	// workloadFX stamps workload features on the response event. Nil when
	// AIQG is off or AIQG_WORKLOAD_FEATURES_ENABLED=false.
	workloadFX *workloadfx.Stamper

	// toolCalls emits gateway tool_call.v1 events (Plan #22 T.5). Nil when
	// off, which is the default; every extraction is skipped then.
	toolCalls *toolcalls.Tracker

	// semCache is the C4 semantic response cache (docs/AIQG-SEMANTIC-CACHING.md).
	// Nil when disabled. Runs on the C1 exact-miss path (L0→L1). In shadow mode
	// it logs would-hits and serves nothing.
	semCache *semcache.Cache
	// semJudge is the C4 L3 async judge (§5, §14.1). Nil unless judging is enabled.
	// Off the hot path: the shadow lookup enqueues sampled near-misses/would-hits
	// and a background worker grades them → labeled pairs + sampled FPR.
	semJudge    *semcache.Loop
	semJudgeCfg semcache.SampleConfig

	// cacheCfgResolver resolves per-tenant cache overrides from aiqg-dashboard-be
	// (docs/AIQG-SEMANTIC-CACHING.md §3, §10). Nil when the dashboard isn't wired,
	// in which case every tenant uses the global defaults below. The resolver is
	// the safe per-tenant enablement path for semantic SERVING.
	cacheCfgResolver *cacheconfig.Resolver
	// credResolver resolves a tenant's stored BYOK vendor key (Plan #14) from
	// aiqg-dashboard-be. Nil when the dashboard isn't wired → BYOK is off and
	// traffic uses per-request / TAS-configured keys exactly as before.
	credResolver *credentials.Resolver
	// semGlobal* are the gateway's global C4 defaults; per-tenant overrides layer
	// over these (nil override field = the global value).
	semGlobalEnabled bool
	semGlobalShadow  bool
	semGlobalMinSim  float64
}

// ServerConfig holds server configuration
type ServerConfig struct {
	Port           string                               `yaml:"port"`
	ReadTimeout    time.Duration                        `yaml:"read_timeout"`
	WriteTimeout   time.Duration                        `yaml:"write_timeout"`
	MaxHeaderBytes int                                  `yaml:"max_header_bytes"`
	Security       *middleware.SecurityMiddlewareConfig `yaml:"security"`
	Validation     *middleware.ValidationConfig         `yaml:"validation"`
	AIQG           *AIQGServerConfig                    `yaml:"aiqg"`
	PromptCache    *PromptCacheConfig                   `yaml:"prompt_cache"`
}

// PromptCacheConfig sets the gateway-wide default for vendor prompt-cache
// behaviour (docs/AIQG-PROMPT-CACHE-CONTROL.md §3). It is the "global default"
// the request-boundary resolver folds a per-request TAS-Prompt-Cache header
// over — the header always wins, and an explicit `off` from the caller wins
// over everything. Absent or empty leaves the built-in default (passthrough)
// in effect, so omitting this block changes nothing.
type PromptCacheConfig struct {
	// DefaultMode is "passthrough", "auto", or "off". An unrecognised value is
	// logged once at construction and ignored (falls back to passthrough)
	// rather than silently applying a mode nobody configured.
	DefaultMode string `yaml:"default_mode"`
}

// aiqgMetricsAdapter implements events.EmitMetricsRecorder by
// delegating to pkg/aiqg/metrics. Defined here (in internal/server)
// because pkg/aiqg/events deliberately avoids importing prometheus
// directly — this is the seam where the dep crosses.
type aiqgMetricsAdapter struct{}

func (aiqgMetricsAdapter) ObserveEmit(emitter string, start time.Time, errPtr *error) {
	metrics.ObserveEmit(emitter, start, errPtr)
}

func (aiqgMetricsAdapter) RecordEvent(resp events.ResponseEnvelope) {
	metrics.RecordEvent(resp)
}

// buildAIQGEmitter constructs the Emitter per the configured type.
//
//	"" or "log" → LogEmitter (default; no infra required)
//	"kafka"     → KafkaEmitter only
//	"both"      → MultiEmitter fanning to log + kafka
//
// Unknown values fall back to log with a warning so a typo doesn't
// crash the deployment.
func buildAIQGEmitter(cfg *AIQGServerConfig, logger *logrus.Logger) (events.Emitter, error) {
	logEmitter := &events.LogEmitter{Logger: logger}

	switch cfg.EmitterType {
	case "", "log":
		return logEmitter, nil

	case "kafka":
		ke, err := events.NewKafkaEmitter(cfg.Kafka.Brokers, cfg.Kafka.Topic)
		if err != nil {
			// Do NOT fail construction: a telemetry backend outage must not take
			// down the serving path (#176). Degrade to the log emitter.
			degradeToLogEmitter(logger, cfg, err, "kafka")
			return logEmitter, nil
		}
		logger.WithFields(logrus.Fields{
			"brokers": cfg.Kafka.Brokers,
			"topic":   cfg.Kafka.Topic,
		}).Info("AIQG Kafka emitter wired")
		return ke, nil

	case "both":
		ke, err := events.NewKafkaEmitter(cfg.Kafka.Brokers, cfg.Kafka.Topic)
		if err != nil {
			degradeToLogEmitter(logger, cfg, err, "both")
			return logEmitter, nil
		}
		logger.WithFields(logrus.Fields{
			"brokers": cfg.Kafka.Brokers,
			"topic":   cfg.Kafka.Topic,
		}).Info("AIQG MultiEmitter (log + kafka) wired")
		return &events.MultiEmitter{Emitters: []events.Emitter{logEmitter, ke}}, nil

	default:
		logger.WithField("emitter_type", cfg.EmitterType).
			Warn("unknown AIQG emitter_type; falling back to log emitter")
		return logEmitter, nil
	}
}

// degradeToLogEmitter handles a Kafka emitter that could not be built at
// startup (broker unreachable). The gateway must keep serving — a telemetry
// backend outage taking down the completion path is the failure #176 fixes — so
// it drops to the log emitter, warns loudly, and raises aiqg_emitter_degraded=1
// for alerting. Events go to stdout (captured by the log collector) instead of
// Kafka until a restart reconnects; the spend/telemetry stream degrades, the
// serving path does not.
func degradeToLogEmitter(logger *logrus.Logger, cfg *AIQGServerConfig, err error, configured string) {
	metrics.EmitterDegraded.Set(1)
	logger.WithError(err).WithFields(logrus.Fields{
		"brokers":            cfg.Kafka.Brokers,
		"topic":              cfg.Kafka.Topic,
		"configured_emitter": configured,
		"metric":             "aiqg_emitter_degraded=1",
	}).Error("AIQG Kafka emitter unavailable at startup — DEGRADING to the log emitter so the gateway keeps serving. " +
		"Events go to stdout (captured by log collection) instead of Kafka until a restart reconnects. " +
		"A Kafka outage costs telemetry, not availability.")
}

// AIQGToolCallEventsConfig mirrors config.AIQGToolCallEventsConfig.
type AIQGToolCallEventsConfig struct {
	Enabled       bool          `yaml:"enabled"`
	ResultTimeout time.Duration `yaml:"result_timeout"`
}

// AIQGServerConfig configures the AIQG ingress wire-up.
//
// In permissive mode (Strict=false), the middleware mounts on the three
// completion endpoints (/chat/completions, /completions, /messages) and
// only activates when an inbound request carries TAS-Auth. Internal
// callers without TAS-Auth pass through untouched — zero behavior change
// for today's traffic.
//
// In strict mode (Strict=true), the same routes return 401 to any
// request missing TAS-Auth or Authorization. Use for a customer-facing
// ingress (`gateway.aiqg.tas.io`) per build-vs-reuse §7.3.
type AIQGServerConfig struct {
	Enabled bool   `yaml:"enabled"`
	Strict  bool   `yaml:"strict"`
	Region  string `yaml:"region"`

	// IPCaptureMode gates client-IP recording on events: "off",
	// "minimized" (truncated prefix; default when empty), "full" (raw).
	IPCaptureMode string `yaml:"ip_capture_mode"`

	// Tokens is the MVP in-memory token store. Used as a fallback
	// when DashboardURL is unset OR when the dashboard-be is
	// degraded at startup. Empty/omitted means no MapResolver is
	// built — events emit with empty tenant fields per the original
	// incremental-rollout path.
	Tokens []tokens.ConfigToken `yaml:"tokens"`

	// Dashboard backend integration. When DashboardURL +
	// DashboardInternalAuthToken are both set, the AIQG middleware
	// uses a DashboardResolver (HTTP client of
	// POST /internal/auth/validate) instead of the in-memory
	// MapResolver. This is the production path; the Secret-mounted
	// Tokens list becomes a bootstrap fallback only.
	DashboardURL               string `yaml:"dashboard_url"`
	DashboardInternalAuthToken string `yaml:"dashboard_internal_auth_token"`

	// LinkageRedisURL enables the deterministic `linked`-tier attribution
	// (tool_call_id echo index). Empty = linkage disabled.
	LinkageRedisURL string `yaml:"linkage_redis_url"`

	// JudgeModel + JudgeSamplePct configure the LLM-as-judge quality layer
	// (§6.6). Empty model or pct<=0 disables judging.
	JudgeModel     string `yaml:"judge_model"`
	JudgeSamplePct int    `yaml:"judge_sample_pct"`
	ShadowEvalPct  int    `yaml:"shadow_eval_pct"`

	// StreamBufferMaxBytes caps the assembled text the gateway keeps for a
	// streamed response so the quality layer can read it (Plan #17a T2
	// Phase 1). 0 uses defaultStreamBufferMaxBytes; negative disables
	// buffering entirely, which returns streaming to being invisible to the
	// judge.
	//
	// The cap is the ONLY bound: the buffer is per in-flight stream, and
	// llm-router-aiqg declares no memory limit (BestEffort, per the cluster
	// policy), so worst case is concurrent streams × this value with nothing
	// to catch it.
	StreamBufferMaxBytes int `yaml:"stream_buffer_max_bytes"`

	// EmitterType selects how AIQG events are published:
	//   "log"   — logrus → Loki (default; works without infra)
	//   "kafka" — sarama SyncProducer → Kafka topic (durable, partitioned)
	//   "both"  — MultiEmitter fans out to both
	// Empty string defaults to "log" so existing deployments stay on
	// the current path without explicit config.
	EmitterType string `yaml:"emitter_type"`

	// Kafka block — read when EmitterType is "kafka" or "both".
	// Brokers takes a list ("host:9092,host:9092") via env override.
	Kafka AIQGKafkaConfig `yaml:"kafka"`

	// Content topic (Plan #24 1b): the text of exchanges a labeling model
	// selects, published asynchronously for the label worker. Uses the Kafka
	// brokers above. Off unless a topic and a use-case prefix are set.
	Content AIQGContentConfig `yaml:"content"`

	// ResponseCache is the C1 exact-match response cache (docs/AIQG-CACHING.md).
	ResponseCache AIQGResponseCacheConfig `yaml:"response_cache"`

	// SDLCTag is SDLC mode A, inline turn-start tagging. Off unless enabled
	// globally and for the request's tenant (see sdlctag.Config).
	SDLCTag sdlctag.Config `yaml:"sdlc_tag"`

	// WorkloadFeatures stamps data.workload_features on response events
	// (internal/workloadfx). The zero value is ON.
	WorkloadFeatures workloadfx.Config `yaml:"workload_features"`

	// ToolCallEvents: gateway tool-call events (Plan #22 T.5). Off by default.
	ToolCallEvents AIQGToolCallEventsConfig `yaml:"tool_call_events"`

	// Affinity keeps a conversation on the provider whose vendor prompt cache
	// is warm. Mirrors config.AIQGAffinityConfig.
	Affinity AIQGAffinityConfig `yaml:"affinity"`

	// Breaker is passive outlier detection + retry budgets
	// (routing-decision.md step 2).
	Breaker AIQGBreakerConfig `yaml:"breaker"`

	// SemCache is the C4 semantic response cache (docs/AIQG-SEMANTIC-CACHING.md).
	SemCache AIQGSemCacheConfig `yaml:"semantic_cache"`

	// RouteRuleExecution gates applying a matched route rule's fallback.chain
	// and limits to live traffic (AIQG-134). Mirrors
	// config.AIQGRouteRuleExecutionConfig.
	RouteRuleExecution AIQGRouteRuleExecutionConfig `yaml:"route_rule_execution"`
}

// AIQGRouteRuleExecutionConfig is the AIQG-134 rollout guard. Enabled turns
// route-rule chain + limits on for every tenant; Tenants turns them on for the
// listed tenant ids only. Both empty (the default) keeps them off.
type AIQGRouteRuleExecutionConfig struct {
	Enabled bool     `yaml:"enabled"`
	Tenants []string `yaml:"tenants"`
}

// AIQGAffinityConfig configures provider affinity. Mirrors
// config.AIQGAffinityConfig (straight field copy in ToServerConfig).
type AIQGAffinityConfig struct {
	Enabled   bool          `yaml:"enabled"`
	KeySource string        `yaml:"key_source"`
	Scope     string        `yaml:"scope"`
	TTL       time.Duration `yaml:"ttl"`
	OnBreak   string        `yaml:"on_break"`
}

// AIQGBreakerConfig configures passive outlier detection. Mirrors
// config.AIQGBreakerConfig (straight field copy in ToServerConfig).
type AIQGBreakerConfig struct {
	Enabled           bool          `yaml:"enabled"`
	ConsecutiveErrors int           `yaml:"consecutive_errors"`
	ErrorRatePercent  int           `yaml:"error_rate_percent"`
	MinRequests       int           `yaml:"min_requests"`
	Window            time.Duration `yaml:"window"`
	EjectFor          time.Duration `yaml:"eject_for"`
	RetryRatio        float64       `yaml:"retry_ratio"`
	MinRetries        int           `yaml:"min_retries"`
}

// AIQGResponseCacheConfig configures the C1 response cache. Mirrors
// config.AIQGResponseCacheConfig (straight field copy in ToServerConfig).
type AIQGResponseCacheConfig struct {
	Enabled               bool          `yaml:"enabled"`
	TTL                   time.Duration `yaml:"ttl"`
	MaxBodyBytes          int           `yaml:"max_body_bytes"`
	AllowNondeterministic bool          `yaml:"allow_nondeterministic"`
	InExperiments         bool          `yaml:"in_experiments"`
}

// AIQGSemCacheConfig configures the C4 semantic cache. Runs on the C1 exact-miss
// path (L0→L1). Mirrors config.AIQGSemCacheConfig.
type AIQGSemCacheConfig struct {
	Enabled       bool          `yaml:"enabled"`
	Shadow        bool          `yaml:"shadow"`         // log would-hit, serve nothing (S1)
	MinSimilarity float64       `yaml:"min_similarity"` // L1 candidate floor (cosine)
	TTL           time.Duration `yaml:"ttl"`
	RedisURL      string        `yaml:"redis_url"`   // redis-semcache (redis-stack)
	OllamaURL     string        `yaml:"ollama_url"`  // embeddings server
	EmbedModel    string        `yaml:"embed_model"` // all-minilm
	Dim           int           `yaml:"dim"`         // 384
	// EmbedProvider selects the L1 backend: "ollama" (default) or "tei". TEI
	// serves langcache-embed-v3-small (§6), which Ollama cannot serve at all.
	// ⚠️ Both are 384-dim, so switching does NOT invalidate stored vectors and
	// the store will silently compare across models — flush the ENTRY keys on
	// cutover, i.e. aiqg:scache:{tenant}:* and NOT aiqg:scache:*. The wildcard
	// also matches the judge's labeled-pair corpus, which is the training data
	// for threshold calibration and must survive a cutover.
	EmbedProvider   string  `yaml:"embed_provider"`
	TEIURL          string  `yaml:"tei_url"`           // TEI base URL when EmbedProvider="tei"
	JudgeDailyUSD   float64 `yaml:"judge_daily_usd"`   // L3 judge daily $ cap (§14.1); 0 = unlimited
	JudgeEnabled    bool    `yaml:"judge_enabled"`     // L3 async judge on (opt-in opex)
	JudgeModel      string  `yaml:"judge_model"`       // grader model; empty → AIQG JudgeModel
	JudgeSampleRate float64 `yaml:"judge_sample_rate"` // fraction of eligible lookups graded
}

// AIQGKafkaConfig configures the Kafka emitter. Brokers + topic are
// the minimum; production tuning (compression, idempotence) is set
// inside NewKafkaEmitter.
type AIQGKafkaConfig struct {
	Brokers []string `yaml:"brokers"`
	Topic   string   `yaml:"topic"`
}

// NewServer creates a new server instance
func NewServer(router *routing.Router, config *ServerConfig, logger *logrus.Logger) (*Server, error) {
	server := &Server{
		router: router,
		logger: logger,
		config: config,
	}

	// Parse the gateway-wide prompt-cache default once. An unrecognised value
	// is warned about here — at boot, where an operator will see it — rather
	// than on every request; it then falls back to the built-in default.
	if config.PromptCache != nil && config.PromptCache.DefaultMode != "" {
		if mode, ok := promptcache.ParseMode(config.PromptCache.DefaultMode, ""); ok {
			server.promptCacheDefault = mode
			logger.WithField("default_mode", string(mode)).Info("Prompt-cache default mode configured")
		} else {
			logger.WithField("default_mode", config.PromptCache.DefaultMode).
				Warn("Unrecognised prompt_cache.default_mode; using the built-in default (passthrough)")
		}
	}

	// llm_router_provider_health reads the router at scrape time rather than
	// mirroring a gauge, so it cannot go stale. Registered once; a duplicate
	// registration (a second NewServer in the same process, as tests do) is
	// not fatal — the collector is already wired to the same source.
	if err := routermetrics.RegisterProviderHealth(func() map[string]bool {
		out := map[string]bool{}
		for provider, health := range router.GetHealthStatus() {
			out[provider] = health != nil && health.Status == "healthy"
		}
		return out
	}); err != nil {
		var dup prometheus.AlreadyRegisteredError
		if !errors.As(err, &dup) {
			return nil, fmt.Errorf("failed to register provider health metric: %w", err)
		}
	}
	// The classified reason beside the 1/0, so an alert can distinguish "our
	// account is out of credit" from "the vendor is down" (OPS-55).
	if err := routermetrics.RegisterProviderUnhealthyReason(func() map[string]string {
		out := map[string]string{}
		for provider, health := range router.GetHealthStatus() {
			if health != nil && health.Status != "healthy" {
				reason := health.Reason
				if reason == "" {
					reason = "other"
				}
				out[provider] = reason
			}
		}
		return out
	}); err != nil {
		var dup prometheus.AlreadyRegisteredError
		if !errors.As(err, &dup) {
			return nil, fmt.Errorf("failed to register provider unhealthy-reason metric: %w", err)
		}
	}

	// Initialize security middleware if configured
	if config.Security != nil {
		securityMiddleware, err := middleware.NewSecurityMiddleware(config.Security, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize security middleware: %w", err)
		}
		server.securityMiddleware = securityMiddleware
	}

	// Initialize validation middleware if configured
	if config.Validation != nil {
		validationMiddleware, err := middleware.NewValidationMiddleware(config.Validation, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize validation middleware: %w", err)
		}
		server.validationMiddleware = validationMiddleware
	}

	// Initialize AIQG ingress wire-up if enabled. Permissive mode (the
	// MVP default) leaves internal callers untouched — they don't carry
	// TAS-Auth, so the middleware passes them through. Customer-facing
	// requests with TAS-Auth + Authorization enter Path A: timing
	// collector + parsed headers attached to ctx, paired CloudEvents
	// emitted on response completion via LogEmitter → logrus → Loki.
	if config.AIQG != nil && config.AIQG.Enabled {
		// Wire the AIQG events package to push per-emit metrics into the
		// pkg/aiqg/metrics registry. The events package keeps its
		// recorder interface so it doesn't take a prometheus dep
		// directly; this server-side adapter is the bridge.
		events.MetricsRecorder = aiqgMetricsAdapter{}

		// Select emitter per config. Default = log (matches prior behavior).
		emitter, err := buildAIQGEmitter(config.AIQG, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to build AIQG emitter: %w", err)
		}
		server.aiqgEmitter = emitter

		// Build the token resolver. Priority:
		//   1. DashboardResolver (HTTP client of aiqg-dashboard-be) —
		//      production path, lets ops manage tokens through the
		//      dashboard UI instead of redeploying the Secret.
		//   2. MapResolver from the K8s Secret — bootstrap / fallback
		//      for when dashboard-be isn't yet reachable.
		//   3. Nil — middleware accepts any bearer as opaque, events
		//      carry empty tenant fields (incremental-rollout path).
		var resolver tokens.Resolver
		switch {
		case config.AIQG.DashboardURL != "" && config.AIQG.DashboardInternalAuthToken != "":
			dr, err := tokens.NewDashboardResolver(config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken)
			if err != nil {
				return nil, fmt.Errorf("failed to build AIQG DashboardResolver: %w", err)
			}
			resolver = dr
			logger.WithField("dashboard_url", config.AIQG.DashboardURL).
				Info("AIQG token resolver: DashboardResolver (HTTP client of aiqg-dashboard-be)")
		case len(config.AIQG.Tokens) > 0:
			mr := tokens.NewMapResolver(config.AIQG.Tokens)
			resolver = mr
			logger.WithField("token_count", mr.Len()).
				Info("AIQG token resolver: MapResolver (K8s Secret) — set aiqg.dashboard_url to switch to the dashboard-be HTTP resolver")
		default:
			if config.AIQG.Strict {
				// #173: strict + no resolver is a misconfiguration, not a
				// rollout state. Say so loudly — the ingress will now fail
				// closed (401) on every request until the token Secret is
				// populated or a dashboard resolver is configured.
				logger.Error("AIQG token resolver: NONE while strict mode is ON — " +
					"the token list is empty and no dashboard_url is set. The ingress " +
					"will reject ALL requests with 401 until you populate the token " +
					"Secret or set aiqg.dashboard_url. (Failing closed by design.)")
			} else {
				logger.Info("AIQG token resolver: none — events emit with empty tenant fields")
			}
		}

		// Phase 4.0 — build the policy bundle resolver alongside the
		// token resolver. Reuses the same dashboard URL + internal
		// auth token; only constructed when both are configured.
		// Nil PolicyResolver leaves events without a
		// resolved_policy_bundle field (pre-4.0 behavior).
		var policyResolver policy.Resolver
		if config.AIQG.DashboardURL != "" && config.AIQG.DashboardInternalAuthToken != "" {
			pr, err := policy.NewDashboardResolver(config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken)
			if err != nil {
				return nil, fmt.Errorf("failed to build AIQG policy.DashboardResolver: %w", err)
			}
			policyResolver = pr
			logger.WithField("dashboard_url", config.AIQG.DashboardURL).
				Info("AIQG policy resolver: DashboardResolver (Phase 4.0 — observation only)")
		} else {
			logger.Info("AIQG policy resolver: none — events emit without resolved_policy_bundle")
		}

		// Deterministic `linked`-tier store (tool_call_id echo index).
		// Redis-backed when AIQG_LINKAGE_REDIS_URL is set; nil otherwise
		// (linkage disabled — events emit without step/parent topology).
		var linkageStore linkage.Store
		// Prompt-cache opportunity probe (P0, docs/AIQG-PROMPT-CACHE-CONTROL.md
		// §9). Shares the linkage Redis client — same lifecycle, same tenant
		// scoping, its own key namespace (aiqg:pcp:) and its own 5m TTL (one
		// vendor cache lifetime, not linkage's 1h). Nil when Redis isn't
		// configured: the probe needs a fleet-wide index to be meaningful, and
		// a per-pod MemoryProbe would under-count across replicas rather than
		// fail honestly.
		var cacheProbe promptcache.Probe
		// sharedRedis is reused by every AIQG Redis consumer (linkage, the P0
		// probe, and the C1 response cache) — one client, one lifecycle.
		var sharedRedis redis.UniversalClient
		if config.AIQG.LinkageRedisURL != "" {
			if opt, err := redis.ParseURL(config.AIQG.LinkageRedisURL); err != nil {
				logger.WithError(err).Warn("AIQG linkage: invalid AIQG_LINKAGE_REDIS_URL; linkage disabled")
			} else {
				rc := redis.NewClient(opt)
				sharedRedis = rc
				linkageStore = linkage.NewRedisStore(rc, 0)
				cacheProbe = promptcache.NewRedisProbe(rc, 0)
				logger.WithField("redis_addr", opt.Addr).Info("AIQG linkage: tool_call_id echo index enabled (linked tier)")
				logger.WithFields(logrus.Fields{"redis_addr": opt.Addr, "ttl": promptcache.DefaultTTL}).
					Info("AIQG prompt-cache probe enabled (P0 measure-only: reports prefix reuse, changes no requests)")
			}
		}

		// Gateway tool-call events (Plan #22 T.5). Needs the shared Redis: the
		// pending-call store must be the same for every replica, or an echo
		// that lands on another pod would never find its call and the call
		// would be swept as no_result. Without Redis the feature stays off
		// rather than reporting wrong outcomes.
		if config.AIQG.ToolCallEvents.Enabled {
			pub := events.AsToolCallPublisher(server.aiqgEmitter)
			switch {
			case sharedRedis == nil:
				logger.Warn("AIQG tool-call events requested but AIQG_LINKAGE_REDIS_URL is not set; tool-call events DISABLED")
			case pub == nil:
				logger.Warn("AIQG tool-call events requested but the AIQG emitter cannot publish them; tool-call events DISABLED")
			default:
				server.toolCalls = toolcalls.New(toolcalls.NewRedisStore(sharedRedis), pub, logger,
					toolcalls.Config{ResultTimeout: config.AIQG.ToolCallEvents.ResultTimeout},
					toolcalls.Hooks{
						Emitted: func(o string) { routermetrics.ToolCallEventsTotal.WithLabelValues(o).Inc() },
						Dropped: func(r string, n int) { routermetrics.ToolCallEventsDroppedTotal.WithLabelValues(r).Add(float64(n)) },
					})
				logger.WithField("result_timeout", config.AIQG.ToolCallEvents.ResultTimeout).
					Info("AIQG tool-call events enabled (com.tas.aiqg.tool_call.v1, observed_by=gateway)")
			}
		}

		// SDLC mode A (inline turn-start tagging). New returns nil unless the
		// global switch is on AND at least one tenant is named, so the default
		// config never constructs a tagger and never reads a message.
		if t := sdlctag.New(config.AIQG.SDLCTag, logger); t != nil {
			server.sdlcTagger = t
			logger.WithFields(logrus.Fields{
				"tenants": len(config.AIQG.SDLCTag.Tenants),
				"budget":  config.AIQG.SDLCTag.Budget.String(),
			}).Warn("SDLC mode A inline tagging ENABLED (tag-only: flags, no text, no turn act)")
		}

		// Workload features (D1): on unless switched off. Built after the
		// response is written, so it adds nothing to a request's latency.
		server.workloadFX = workloadfx.New(config.AIQG.WorkloadFeatures, logger)
		logger.WithField("enabled", server.workloadFX != nil).
			Info("AIQG workload features on response events (data.workload_features)")

		// C1 exact-match response cache (docs/AIQG-CACHING.md). Prefers the
		// shared Redis (correct across replicas); falls back to a per-pod
		// in-memory cache when Redis isn't configured, so a single-replica dev
		// deploy still exercises the feature. Off unless explicitly enabled.
		if config.AIQG.ResponseCache.Enabled {
			ttl := config.AIQG.ResponseCache.TTL
			if ttl <= 0 {
				ttl = 5 * time.Minute
			}
			server.respCacheCfg = responsecache.Config{
				Enabled:              true,
				TTL:                  ttl,
				RequireDeterministic: !config.AIQG.ResponseCache.AllowNondeterministic,
				MaxBodyBytes:         config.AIQG.ResponseCache.MaxBodyBytes,
				InExperiments:        config.AIQG.ResponseCache.InExperiments,
			}
			backend := "memory"
			if sharedRedis != nil {
				server.respCache = responsecache.NewRedisCache(sharedRedis)
				backend = "redis"
			} else {
				server.respCache = responsecache.NewMemoryCache(0)
			}
			logger.WithFields(logrus.Fields{
				"backend":               backend,
				"ttl":                   ttl,
				"require_deterministic": server.respCacheCfg.RequireDeterministic,
			}).Info("AIQG response cache enabled (C1 exact-match)")
		}

		// Passive outlier detection + retry budgets (routing-decision.md step
		// 2). Prefers the shared Redis so breaker state is FLEET-WIDE: with
		// per-replica state each replica must independently learn a provider
		// is bad, and a recovering provider would get one half-open probe per
		// replica instead of one in total. The memory fallback keeps the
		// gateway working without Redis, and the log line names the downgrade
		// so the weaker guarantee is never silently in force.
		{
			bcfg := breaker.Config{
				ConsecutiveErrors: config.AIQG.Breaker.ConsecutiveErrors,
				ErrorRatePercent:  config.AIQG.Breaker.ErrorRatePercent,
				MinRequests:       config.AIQG.Breaker.MinRequests,
				Window:            config.AIQG.Breaker.Window,
				EjectFor:          config.AIQG.Breaker.EjectFor,
				RetryRatio:        config.AIQG.Breaker.RetryRatio,
				MinRetries:        config.AIQG.Breaker.MinRetries,
			}
			// Construct-ALWAYS: the breaker (with its store) exists regardless
			// of the env default, so a per-tenant control can enable it at
			// request time even when AIQG_BREAKER_ENABLED is off. The env flag
			// becomes the DEFAULT the per-tenant control folds over — not the
			// switch that decides whether the manager exists at all. With the
			// default off and no tenant opting in, nothing records an outcome,
			// so the store stays empty and behaviour is identical to today.
			var store breaker.Store
			backend := "memory (per-replica — breaker state is NOT shared across pods)"
			if sharedRedis != nil {
				store = breaker.NewRedisStore(sharedRedis)
				backend = "redis (fleet-wide)"
			} else {
				store = breaker.NewMemoryStore()
			}
			b := breaker.New(store, bcfg)
			router.SetBreaker(b)
			router.SetBreakerDefaultEnabled(config.AIQG.Breaker.Enabled)
			if config.AIQG.Breaker.Enabled {
				// Switching hysteresis shares the same fleet-wide store choice:
				// per-replica dwell is no dwell at all. Left gated on the env
				// default — switching is a separate feature from the cooldown
				// this control governs, so constructing it unconditionally would
				// silently change switching behaviour for default-off gateways.
				if sharedRedis != nil {
					router.SetDwellStore(routing.NewRedisDwellStore(sharedRedis))
				} else {
					router.SetDwellStore(routing.NewMemoryDwellStore())
				}
				eff := b.Config()
				logger.WithFields(logrus.Fields{
					"backend":            backend,
					"consecutive_errors": eff.ConsecutiveErrors,
					"error_rate_percent": eff.ErrorRatePercent,
					"min_requests":       eff.MinRequests,
					"window":             eff.Window,
					"eject_for":          eff.EjectFor,
					"retry_ratio":        eff.RetryRatio,
				}).Info("AIQG breaker enabled by default (passive outlier detection + retry budget)")
			} else {
				logger.WithField("backend", backend).
					Info("AIQG breaker constructed, default-off (enable per-tenant via control plane)")
			}
		}

		// Provider affinity (routing-decision.md §5.5). Prefers the shared Redis
		// so affinity is FLEET-WIDE: per-replica state would send the same
		// conversation to a different provider depending on which pod answered,
		// rebuilding the vendor cache each time — exactly the cost affinity
		// exists to avoid.
		{
			// Construct-ALWAYS, same rationale as the breaker above: the manager
			// (with its store) exists regardless of the env default so a
			// per-tenant control can turn affinity on at request time even when
			// AIQG_AFFINITY_ENABLED is off. The env flag is captured as the
			// default the control folds over; the per-request gate in
			// resolveAffinity/recordAffinity honours it. With the default off and
			// no tenant opting in, that gate short-circuits and affinity never
			// acts — identical to today, and a rule's affinity block alone does
			// NOT silently enable it.
			acfg := affinity.Config{
				KeySource: config.AIQG.Affinity.KeySource,
				Scope:     config.AIQG.Affinity.Scope,
				TTL:       config.AIQG.Affinity.TTL,
				OnBreak:   affinity.OnBreak(config.AIQG.Affinity.OnBreak),
			}
			if acfg.KeySource == "" {
				acfg.KeySource = "conversation"
			}
			var store affinity.Store
			backend := "memory (per-replica — affinity is NOT shared across pods)"
			if sharedRedis != nil {
				store = affinity.NewRedisStore(sharedRedis)
				backend = "redis (fleet-wide)"
			} else {
				store = affinity.NewMemoryStore()
			}
			server.affinity = affinity.New(store, acfg)
			server.affinityDefaultEnabled = config.AIQG.Affinity.Enabled
			server.routeRuleExec = newRouteRuleSwitch(config.AIQG.RouteRuleExecution)
			logger.WithFields(logrus.Fields{
				"all_tenants": config.AIQG.RouteRuleExecution.Enabled,
				"tenants":     len(server.routeRuleExec.tenants),
			}).Info("AIQG route-rule execution (fallback.chain + limits) configured")
			if config.AIQG.Affinity.Enabled {
				logger.WithFields(logrus.Fields{
					"backend":    backend,
					"key_source": acfg.KeySource,
					"scope":      acfg.Scope,
					"on_break":   acfg.OnBreak,
				}).Info("AIQG provider affinity enabled by default (keeps a conversation on a warm vendor cache)")
			} else {
				logger.WithField("backend", backend).
					Info("AIQG provider affinity constructed, default-off (enable per-tenant via control plane)")
			}
		}

		// C4 semantic response cache (docs/AIQG-SEMANTIC-CACHING.md). Runs on the
		// C1 exact-miss path (L0→L1). Uses the dedicated redis-semcache (FT.* FLAT
		// index) + Ollama embeddings — both separate from the shared AIQG Redis.
		// Default shadow: it embeds, searches, and runs the L2 gate, but SERVES
		// NOTHING — it only logs what WOULD have hit (§15 S1). Disabled unless a
		// redis + ollama URL are configured.
		if config.AIQG.SemCache.Enabled && config.AIQG.SemCache.RedisURL != "" && config.AIQG.SemCache.OllamaURL != "" {
			if opt, err := redis.ParseURL(config.AIQG.SemCache.RedisURL); err != nil {
				logger.WithError(err).Warn("AIQG semantic cache: invalid redis_url; semantic cache disabled")
			} else {
				dim := config.AIQG.SemCache.Dim
				if dim <= 0 {
					dim = 384
				}
				minSim := config.AIQG.SemCache.MinSimilarity
				if minSim <= 0 {
					minSim = 0.95
				}
				ttl := config.AIQG.SemCache.TTL
				if ttl <= 0 {
					ttl = 30 * time.Minute
				}
				scRedis := redis.NewClient(opt)
				store := semcache.NewRedisStore(scRedis, dim)
				if ierr := store.EnsureIndex(context.Background()); ierr != nil {
					logger.WithError(ierr).Warn("AIQG semantic cache: FT.CREATE failed; semantic cache disabled")
				} else {
					// L1 embedding backend. Default stays Ollama so this is a
					// no-op upgrade; "tei" selects the TEI path that serves
					// langcache-embed-v3-small (§6 — the model chosen for cache
					// matching, which Ollama cannot serve).
					var embed semcache.Embedder
					if strings.EqualFold(config.AIQG.SemCache.EmbedProvider, "tei") {
						teiURL := config.AIQG.SemCache.TEIURL
						if teiURL == "" {
							logger.Warn("AIQG semantic cache: embed_provider=tei but tei_url is empty; falling back to Ollama")
							embed = semcache.NewOllamaEmbedder(config.AIQG.SemCache.OllamaURL, config.AIQG.SemCache.EmbedModel, dim)
						} else {
							logger.WithField("tei_url", teiURL).Info("AIQG semantic cache: using TEI embedder")
							embed = semcache.NewTEIEmbedder(teiURL, dim)
						}
					} else {
						embed = semcache.NewOllamaEmbedder(config.AIQG.SemCache.OllamaURL, config.AIQG.SemCache.EmbedModel, dim)
					}
					server.semCache = semcache.New(semcache.Config{
						Enabled:       true,
						Shadow:        config.AIQG.SemCache.Shadow,
						MinSimilarity: minSim,
						CandidateK:    5,
						TTL:           ttl,
					}, store, embed)
					// Remember the global C4 defaults so per-tenant overrides can
					// layer over them (cacheconfig resolver, below).
					server.semGlobalEnabled = true
					server.semGlobalShadow = config.AIQG.SemCache.Shadow
					server.semGlobalMinSim = minSim
					logger.WithFields(logrus.Fields{
						"redis_addr":     opt.Addr,
						"shadow":         config.AIQG.SemCache.Shadow,
						"min_similarity": minSim,
						"embed_model":    config.AIQG.SemCache.EmbedModel,
						"dim":            dim,
					}).Info("AIQG semantic cache enabled (C4 — shadow: logs would-hits, serves nothing)")

					// C4 L3 judge (§5, §14.1): opt-in, off the hot path. Grades
					// sampled near-misses/would-hits → labeled pairs (Redis) + the
					// sampled FPR, under a hard daily $ cap. Nil when disabled.
					server.semJudge, server.semJudgeCfg = buildSemJudge(config.AIQG.SemCache, config.AIQG.JudgeModel, router, scRedis, logger)
					if server.semJudge != nil {
						go server.semJudge.Run(context.Background())
						registerSemJudgeMetrics(server.semJudge, logger)
					}
				}
			}
		}

		// Experiments runner resolver (Phase D). Reuses the dashboard URL +
		// internal auth token; loads each tenant's active (dry_run+running)
		// experiments on a TTL cache and assigns requests to variants. Nil
		// when the dashboard isn't configured — no assignment, no stamping.
		var experimentResolver *experiments.Resolver
		if config.AIQG.DashboardURL != "" && config.AIQG.DashboardInternalAuthToken != "" {
			loader := experiments.NewHTTPLoader(config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken)
			experimentResolver = experiments.NewResolver(loader, 0) // 0 = 30s TTL default
			logger.WithField("dashboard_url", config.AIQG.DashboardURL).
				Info("AIQG experiments resolver enabled (Phase D)")
		}

		// Per-tenant cache-config resolver (docs/AIQG-SEMANTIC-CACHING.md §3, §10).
		// Reuses the dashboard URL + internal auth token; polls /internal/cache-config
		// on a TTL and applies C1/C4 overrides per request — the safe per-tenant path
		// to opt a tenant into semantic SERVING. Nil when the dashboard isn't wired.
		if config.AIQG.DashboardURL != "" && config.AIQG.DashboardInternalAuthToken != "" {
			ccLoader := cacheconfig.NewHTTPLoader(config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken)
			server.cacheCfgResolver = cacheconfig.NewResolver(ccLoader, 0) // 0 = 30s TTL default
			logger.WithField("dashboard_url", config.AIQG.DashboardURL).
				Info("AIQG per-tenant cache-config resolver enabled")

			// BYOK credential resolver (Plan #14 Phase 2) — resolves the
			// tenant's stored provider key + fallback policy per request.
			server.credResolver = credentials.NewResolver(config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken, 0)
			logger.WithField("dashboard_url", config.AIQG.DashboardURL).
				Info("AIQG BYOK credential resolver enabled")
		}

		server.aiqgAuthOnly = middleware.NewAIQGAuthOnly(middleware.AIQGConfig{
			Strict:   config.AIQG.Strict,
			Logger:   logger,
			Resolver: resolver,
		})
		server.aiqgMiddleware = middleware.NewAIQG(middleware.AIQGConfig{
			Strict:           config.AIQG.Strict,
			Logger:           logger,
			Emitter:          server.aiqgEmitter,
			Region:           config.AIQG.Region,
			IPCaptureMode:    config.AIQG.IPCaptureMode,
			Resolver:         resolver,
			PolicyResolver:   policyResolver,
			Linkage:          linkageStore,
			PromptCache:      cacheProbe,
			Experiments:      experimentResolver,
			ToolCalls:        server.toolCalls,
			WorkloadFeatures: server.workloadFX,
		})
		logger.WithFields(logrus.Fields{
			"strict":           config.AIQG.Strict,
			"region":           config.AIQG.Region,
			"resolver_enabled": resolver != nil,
		}).Info("AIQG ingress enabled on completion routes")

		// LLM-as-judge quality layer (§6.6) — samples completed responses and
		// scores them off the hot path with a third model. Disabled unless a
		// judge model + sample pct + dashboard ingest are all configured.
		server.judge = newJudgeRunner(router, config.AIQG.JudgeModel, config.AIQG.JudgeSamplePct,
			config.AIQG.ShadowEvalPct, experimentResolver,
			config.AIQG.DashboardURL, config.AIQG.DashboardInternalAuthToken,
			server.aiqgEmitter, config.AIQG.Region, server.credResolver, logger)
		if server.judge != nil {
			logger.WithFields(logrus.Fields{
				"judge_model": config.AIQG.JudgeModel,
				"sample_pct":  config.AIQG.JudgeSamplePct,
				"shadow_pct":  config.AIQG.ShadowEvalPct,
			}).Info("AIQG LLM-as-judge enabled")
		}

		// Internal evaluation endpoint for the label worker (Plan #24 1e).
		// Needs the internal auth token to be callable at all, so without it
		// the route is not mounted.
		if config.AIQG.DashboardInternalAuthToken != "" {
			server.evalRunner = newEvalRunner(router, server.aiqgEmitter, config.AIQG.Region, server.credResolver, logger)
			if server.evalRunner != nil {
				server.evalAuthToken = config.AIQG.DashboardInternalAuthToken
			}
		}

		// Content topic for the label worker (Plan #24 1b). Never on the
		// request path: publishing is asynchronous and drops when full.
		server.content = newContentPublisher(config.AIQG.Content, config.AIQG.Kafka.Brokers, logger)
	}

	return server, nil
}

// SetGatekeeper configures the Gatekeeper content scanning client.
func (s *Server) SetGatekeeper(client *gatekeeper.Client, cfg *gatekeeper.Config, bypass *gatekeeper.BypassManager) {
	s.gatekeeper = client
	s.gatekeeperConfig = cfg
	if cfg != nil {
		s.extractionApplyDisabled = cfg.Extraction.ApplyDisabled
	}
	s.tokenizer = newTokenizerFromEnv(s.logger)
	if bypass != nil {
		s.bypassManager = bypass
		s.bypassHandler = gatekeeper.NewBypassHandler(bypass, s.logger)
	}
}

// Handler returns the full HTTP handler (routes + CORS) that Start serves,
// so an end-to-end test can drive the real request path in-process.
func (s *Server) Handler() http.Handler {
	return s.corsMiddleware(s.setupRoutes())
}

// Start starts the HTTP server
func (s *Server) Start() error {
	r := s.setupRoutes()

	s.httpServer = &http.Server{
		Addr: ":" + s.config.Port,
		// CORS wraps the ROUTER, not individual routes. gorilla/mux's r.Use()
		// only runs middleware on MATCHED routes, and the completion routes are
		// registered POST-only — so a browser's OPTIONS preflight fell through
		// to the 404 handler with no CORS headers at all, and every
		// cross-origin request from a browser was blocked before it was ever
		// sent. (Verified against production: OPTIONS /v1/chat/completions
		// returned 404 with no Access-Control-* headers, and the aiqg gateway
		// ingress carries no CORS annotations either.) Wrapping here means
		// preflight is answered for every path, matched or not.
		Handler:        s.corsMiddleware(r),
		ReadTimeout:    s.config.ReadTimeout,
		WriteTimeout:   s.config.WriteTimeout,
		MaxHeaderBytes: s.config.MaxHeaderBytes,
	}

	s.logger.WithField("port", s.config.Port).Info("Starting LLM Router server")
	return s.httpServer.ListenAndServe()
}

// Stop stops the HTTP server gracefully
func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("Stopping LLM Router server")

	// Stop security middleware
	if s.securityMiddleware != nil {
		s.securityMiddleware.Stop()
	}

	// Close gatekeeper
	if s.gatekeeper != nil {
		if err := s.gatekeeper.Close(); err != nil {
			s.logger.WithError(err).Error("Failed to close gatekeeper")
		}
	}

	// Drain queued tool-call events before the producer closes under them.
	if s.toolCalls != nil {
		tctx, tcancel := context.WithTimeout(ctx, 5*time.Second)
		s.toolCalls.Close(tctx)
		tcancel()
	}

	// Flush + close any Kafka producer underneath the AIQG emitter
	// chain. Walks the MultiEmitter to find KafkaEmitter instances.
	closeAIQGEmitter(s.aiqgEmitter, s.logger)
	s.content.close()

	return s.httpServer.Shutdown(ctx)
}

func closeAIQGEmitter(em events.Emitter, log *logrus.Logger) {
	switch e := em.(type) {
	case *events.KafkaEmitter:
		if err := e.Close(); err != nil {
			log.WithError(err).Error("Failed to close AIQG Kafka emitter")
		}
	case *events.MultiEmitter:
		for _, inner := range e.Emitters {
			closeAIQGEmitter(inner, log)
		}
	}
}

// setupRoutes configures all HTTP routes
func (s *Server) setupRoutes() *mux.Router {
	r := mux.NewRouter()

	// Add security middleware first (if enabled)
	if s.securityMiddleware != nil {
		r.Use(s.securityMiddleware.Handler())
	}

	// Add validation middleware (if enabled)
	if s.validationMiddleware != nil {
		r.Use(s.validationMiddleware.Middleware)
	}

	// Add other middleware
	r.Use(s.loggingMiddleware)
	// NOTE: corsMiddleware is applied in Start() around the whole router, not
	// here — r.Use only fires on matched routes, which silently broke preflight.
	// Kept off the mux deliberately; do not re-add it as route middleware.
	r.Use(s.contentTypeMiddleware)

	// API routes
	api := r.PathPrefix("/v1").Subrouter()

	// Wrap the three LLM completion handlers in the AIQG ingress
	// middleware when enabled. Management/health/metrics routes are NOT
	// wrapped — they're internal-only and don't need TAS-* parsing or
	// timing capture. Returns the handler verbatim when AIQG is disabled.
	wrapAIQG := func(h http.HandlerFunc) http.Handler {
		var inner http.Handler = h
		if s.aiqgMiddleware != nil {
			inner = s.aiqgMiddleware(h)
		}
		// Metrics sit outside the AIQG middleware on purpose: a request the
		// gateway rejects (401 malformed/unknown token) is still traffic, and
		// counting it is how an auth outage becomes visible.
		return routermetrics.Middleware(inner)
	}

	// OpenAI compatible endpoints
	api.Handle("/chat/completions", wrapAIQG(s.handleChatCompletion)).Methods("POST")
	api.Handle("/completions", wrapAIQG(s.handleCompletion)).Methods("POST")

	// Anthropic compatible endpoints
	api.Handle("/messages", wrapAIQG(s.handleMessages)).Methods("POST")
	api.Handle("/messages/count_tokens", wrapAIQG(s.handleCountTokens)).Methods("POST")

	// OpenAI-compatible embeddings (client.embeddings.create). Wrapped in AIQG
	// for auth + event emission; routes to the embeddings-capable provider.
	api.Handle("/embeddings", wrapAIQG(s.handleEmbeddings)).Methods("POST")

	// OpenAI Responses API (client.responses.create). Translated at the
	// boundary and run through the shared chat pipeline, like /v1/messages.
	api.Handle("/responses", wrapAIQG(s.handleResponses)).Methods("POST")

	// OpenAI-compatible model discovery (client.models.list()/retrieve()).
	// Authenticated since SEC-18: it publishes the configured model inventory,
	// so on the strict ingress it needs a gateway token (TAS-Auth, or the SDK's
	// native Authorization/x-api-key slot). Only the token check runs — not the
	// completion pipeline, which would emit a completion-shaped event per call.
	// The internal, non-strict ingress still passes tokenless callers through.
	wrapAIQGAuth := func(h http.HandlerFunc) http.Handler {
		if s.aiqgAuthOnly != nil {
			return s.aiqgAuthOnly(h)
		}
		return h
	}
	api.Handle("/models", wrapAIQGAuth(s.handleListModels)).Methods("GET")
	api.Handle("/models/{model}", wrapAIQGAuth(s.handleGetModel)).Methods("GET")

	// Router management endpoints
	api.HandleFunc("/providers", s.handleListProviders).Methods("GET")
	api.HandleFunc("/providers/{name}", s.handleGetProvider).Methods("GET")
	api.HandleFunc("/health", s.handleHealthCheck).Methods("GET")
	api.HandleFunc("/health/{name}", s.handleProviderHealth).Methods("GET")
	api.HandleFunc("/capabilities", s.handleCapabilities).Methods("GET")
	// Versioned price list (model-fit.md §4.6, BE-9). Unwrapped like
	// /capabilities: provider metadata, read in-cluster by the dashboard.
	api.HandleFunc("/pricing", s.handlePricing).Methods("GET")
	// Provider-fleet breaker state, for the operator health panel.
	api.HandleFunc("/breaker", s.handleBreakerStatus).Methods("GET")
	api.HandleFunc("/routing/decision", s.handleRoutingDecision).Methods("POST")

	// Model registry admin (epic #2, Phase 5). 503 when the registry is disabled.
	api.HandleFunc("/registry/sync", s.handleRegistrySync).Methods("POST")
	api.HandleFunc("/registry/models", s.handleListRegistryModels).Methods("GET")
	api.HandleFunc("/registry/models/{provider}", s.handleListProviderModels).Methods("GET")
	api.HandleFunc("/registry/status", s.handleRegistryStatus).Methods("GET")
	api.HandleFunc("/registry/validate", s.handleValidateModel).Methods("POST")

	// Bypass token management endpoints
	if s.bypassHandler != nil {
		s.bypassHandler.RegisterRoutes(r)
	}

	// Internal evaluation endpoint (Plan #24 1e). Unwrapped by AIQG on
	// purpose: this is the gateway's own evaluation spend, not tenant traffic,
	// and it is emitted as a synthetic eval event instead.
	if s.evalRunner != nil && s.evalAuthToken != "" {
		r.HandleFunc(evalCompletePath, s.handleEvalComplete).Methods("POST")
	}

	// Health check endpoint (no /v1 prefix)
	r.HandleFunc("/health", s.handleHealthCheck).Methods("GET")

	// Metrics endpoint for Prometheus scraping. Served from a real
	// client_golang registry; the hand-rolled handler that used to back this
	// derived its values from wall-clock time (see internal/metrics).
	r.Handle("/metrics", promhttp.HandlerFor(routermetrics.Registry, promhttp.HandlerOpts{})).Methods("GET")

	// AIQG metrics endpoint — separate registry served via promhttp.
	// Scraped independently by Prometheus per shared-monitoring config.
	r.Handle("/aiqg/metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{})).Methods("GET")

	// Swagger UI documentation endpoints
	s.setupSwaggerRoutes(r)

	return r
}

// Middleware

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Create a custom response writer to capture status code
		wrapped := &responseWriter{ResponseWriter: w, statusCode: 200}

		next.ServeHTTP(wrapped, r)

		s.logger.WithFields(logrus.Fields{
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      wrapped.statusCode,
			"duration_ms": time.Since(start).Milliseconds(),
			"user_agent":  r.UserAgent(),
			"remote_addr": r.RemoteAddr,
		}).Info("HTTP request")
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		// Include the AIQG gateway auth header (TAS-Auth) and Anthropic's
		// native headers (x-api-key, anthropic-version) so a browser-side
		// OpenAI/Anthropic SDK pointed at the gateway can preflight-clear its
		// credentials. TAS-* control headers are allowed for power users who
		// set them via default_headers.
		// TAS-Agent-*/TAS-Flow-Id/TAS-Conversation-Id/baggage are the agent-flow
		// attribution headers. Without them in this list a browser client can
		// send traffic but not attribute it, so its own requests show up
		// unattributed in Traffic Explorer — which is where the UI displays them.
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, TAS-Auth, anthropic-version, TAS-Upstream-Authorization, TAS-Source-App, TAS-Agent-Id, TAS-Agent-Name, TAS-Agent-Version, TAS-Flow-Id, TAS-Conversation-Id, TAS-Cache, TAS-Prompt-Cache, TAS-Prompt-Cache-TTL, TAS-Synthetic, TAS-Labels, baggage")
		// Let browser clients read the routing-decision headers (moved off
		// the SSE stream), the AIQG response-event id, and the cache verdict.
		// X-TAS-Cache (hit | semantic_hit | bypass; absent on a miss) is the
		// only signal a browser has for whether a response came from cache —
		// the cache fields are not promoted into Loki labels either, so
		// without exposing it a client cannot tell a hit from a miss at all.
		w.Header().Set("Access-Control-Expose-Headers", "X-TAS-Router-Provider, X-TAS-Router-Model, X-TAS-Router-Request-Id, X-TAS-Router-Attempt-Count, X-TAS-Router-Fallback-Used, X-TAS-Router-Estimated-Cost, TAS-Response-Event-Id, X-TAS-Cache")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) contentTypeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" || r.Method == "PUT" {
			contentType := r.Header.Get("Content-Type")
			if contentType != "application/json" && contentType != "" {
				s.writeErrorResponse(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Handlers

// handleChatCompletion handles OpenAI-compatible chat completion requests
func (s *Server) handleChatCompletion(w http.ResponseWriter, r *http.Request) {
	var req types.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	// Generate request ID if not provided
	if req.ID == "" {
		req.ID = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	req.Timestamp = time.Now()

	// AIQG: heuristically classify the workflow from request shape so
	// the CLEAR latency scorer uses a sensible SLA when the caller
	// didn't send a TAS-Workflow header. Empty result is a no-op.
	wf := workflow.Classify(&req)
	// AIQG (Phase 4.1): refine the policy bundle now that the requested
	// model + workflow are known, so route rules targeting by model/workflow
	// take effect. Matches the REQUESTED model (before any experiment
	// override), consistent with experiment cohort matching below. No-op
	// outside AIQG / when an explicit bundle header pinned the choice.
	middleware.ResolveBundleForRouting(r.Context(), req.Model, wf, r.URL.Path)
	// A resolved route rule may steer this request to a specific provider
	// (routing-decision.md §5.2). Pin it on the context so the router prefers
	// it over the configured strategy; the pin is not honoured when the
	// provider is unconfigured or unhealthy, and the router records why.
	reqCtx := r.Context()
	ctxChanged := false
	// Breaker visibility: routing records each target it refuses because its
	// breaker is open; stamped onto the event when the handler ends, success
	// or failure (an all-ejected request fails in Route, and that is the one
	// whose skips matter most). Only when a breaker is attached, so a gateway
	// without one is byte-for-byte unchanged.
	if br := s.router.Breaker(); br.Enabled() {
		reqCtx = routing.WithBreakerSkips(reqCtx)
		ctxChanged = true
		defer stampBreakerSkips(reqCtx)
	}
	if tgt := middleware.ResolvedTarget(reqCtx); tgt != nil && tgt.Provider != "" {
		reqCtx = routing.WithPinnedProvider(reqCtx, tgt.Provider)
		if tgt.Model != "" {
			req.Model = tgt.Model
		}
		ctxChanged = true
	}
	// A matched rule may also tighten or loosen this request's resilience
	// thresholds. Carried on the context for the same reason as the pin: it is
	// routing metadata that must never reach a vendor payload.
	if h, b := middleware.ResolvedResilience(reqCtx); h != nil || b != nil {
		reqCtx = routing.WithResilience(reqCtx, h, b)
		ctxChanged = true
	}
	// The tenant's per-tenant feature switches (breaker/affinity), folded over
	// the gateway env defaults at the point each feature is consulted. Carried
	// onto the routing context so the breaker — which lives in the routing
	// package and cannot import the middleware — can read them. Nil is a no-op.
	if ctrl := middleware.ResolvedControls(reqCtx); ctrl != nil {
		reqCtx = routing.WithControls(reqCtx, ctrl)
		// Thread the tenant so the breaker can key its state per tenant when
		// isolation is on; a no-op for the shared default.
		reqCtx = routing.WithBreakerTenant(reqCtx, middleware.ResolvedTenantFromContext(reqCtx))
		ctxChanged = true
	}
	// The failover chain and the tenant's constraints. Attached even when only
	// constraints are present: they bound routing whether or not a rule
	// configured failover, including on the default path where no rule matched.
	// Context/output caps (step 7). Attached before routing so the pre-flight
	// check and the fallback walk both see them.
	if lim := middleware.ResolvedLimits(reqCtx); !lim.IsZero() {
		reqCtx = routing.WithLimits(reqCtx, lim)
		ctxChanged = true
	}
	// Quality gates run BEFORE selection, so they are attached first: they
	// filter the candidate set that selection then prices.
	if sig, quality := middleware.ResolvedSignals(reqCtx); !sig.IsZero() {
		reqCtx = routing.WithSignals(reqCtx, sig, quality)
		reqCtx = routing.WithGateContext(reqCtx, req.Model)
		ctxChanged = true
		// Exclusions are collected during routing; stamped after, so the event
		// carries what the gate actually did on this request.
		defer func() {
			ex, note := routing.GateExclusions(reqCtx)
			middleware.StampSignals(reqCtx, toMiddlewareExclusions(ex), note)
			middleware.StampSignalLevels(reqCtx, toMiddlewareLevels(routing.GateLevels(reqCtx)))
		}()
	}
	// Selection strategy + hysteresis + the measured verbosity table.
	if sel, sw, verb := middleware.ResolvedSelection(reqCtx); !sel.IsZero() || !sw.IsZero() || len(verb) > 0 {
		reqCtx = routing.WithSelection(reqCtx, sel, sw, verb, affinityKeyFor(r))
		reqCtx = routing.WithWorkflow(reqCtx, r.Header.Get("TAS-Workflow"))
		ctxChanged = true
	}
	// The bundle's provider allowlist (Plan #24 2c) rides the same chain as
	// the tenant's constraints, so every path that consults one consults both.
	if fb, cons := middleware.ResolvedFallback(reqCtx); fb != nil || cons != nil || !middleware.ResolvedProviders(reqCtx).IsZero() {
		reqCtx = routing.WithChain(reqCtx, routing.NewChain(fb, cons).WithProviders(middleware.ResolvedProviders(reqCtx)))
		ctxChanged = true
	}
	// Prompt-cache control (docs/AIQG-PROMPT-CACHE-CONTROL.md §3). Applied
	// here — after resolution, before the vendor call — because the mode may
	// come from the matched route as well as the request header.
	s.applyPromptCacheMode(r, &req)
	// Affinity is resolved AFTER the chain is on the context, because the
	// usable predicate consults constraints — a warm cache on a denied vendor
	// must never be offered in the first place.
	if ctxChanged {
		r = r.WithContext(reqCtx)
	}
	// Resolve affinity AFTER r carries the finalized routing context (chain,
	// constraints, controls). Previously this ran first and then the
	// r.WithContext(reqCtx) above discarded affinity's decision whenever any
	// resolution changed the context — which enabling a per-tenant control
	// always does.
	r, _ = s.resolveAffinity(r, &req)
	// AIQG experiments (Phase D): resolve the variant claiming this request on
	// the REQUESTED model + workflow (the cohort matches what the caller
	// asked), then — for a running experiment — apply the variant's override
	// (model swap / param sweep) BEFORE routing + stamping, so the event
	// reflects the SERVED config. dry_run returns Apply=false (stamped only).
	// AIQG-139: the model the caller asked for, before an experiment override
	// or any fallback can replace it.
	middleware.StampRequestedModel(r.Context(), req.Model)
	var expReduction *policy.ReductionPolicy
	if d := middleware.ResolveExperimentForRouting(r.Context(), req.Model, wf, r.URL.Path); d != nil && d.Apply {
		applyExperimentOverride(&req, d.Override)
		// An extraction variant carries a `reduction` block in its override.
		// It takes precedence over the bundle's resolved reduction and, in
		// apply mode, actually shrinks the payload below (Plan #7 Phase 3).
		expReduction = parseOverrideReduction(d.Override)
	}
	// AIQG: stamp the (possibly overridden) model + streaming flag onto the
	// routing sidecar so the response event carries them. No-op outside AIQG.
	middleware.StampModel(r.Context(), req.Model)
	middleware.StampStreaming(r.Context(), req.Stream)
	middleware.StampWorkflow(r.Context(), wf)
	// AIQG (Plan #17a T2 Phase 0a): whether this request asked for anything a
	// body-derived Efficacy sub-metric could check. Stamped here, after any
	// experiment override, so it describes the config actually served.
	middleware.StampEfficacyApplicability(r.Context(),
		req.ResponseFormat != nil, len(req.Tools) > 0)
	// AIQG (linked tier): tool_call_ids this request echoes (role=tool) so
	// the middleware can prove which flow/step it continues.
	middleware.StampEchoedToolCalls(r.Context(), echoedToolCallIDs(&req))
	// AIQG (Plan #22 T.5): offered toolset + first-seen tool results, for
	// tool-call events. No-op unless the tracker is on.
	s.stampToolCallRequest(r.Context(), &req)
	// AIQG (prefix-chaining tier): hash of the conversation prefix this
	// request continues, so the middleware can recognize a tool-less
	// multi-turn thread it previously served.
	middleware.StampPrefixHash(r.Context(), conversationPrefixHash(&req))
	// AIQG (fingerprinted tier): structural signature (toolset + config) so
	// untagged programmatic traffic resolves to an inferred agent surrogate.
	middleware.StampFingerprint(r.Context(), agentFingerprint(&req))
	// AIQG (SDLC mode A): turn-start flags — booleans, counts and a length
	// bucket, never text or a turn act. Gated on the AIQG sidecar too, so a
	// non-AIQG request never reaches the extractor. Tag is fail-open (nil on
	// panic) and switches itself off after repeated budget overruns.
	if s.sdlcTagger != nil && middleware.RoutingFromContext(r.Context()) != nil {
		middleware.StampSDLCTurnStart(r.Context(),
			s.sdlcTagger.Tag(middleware.ResolvedTenantFromContext(r.Context()), req.Messages))
	}
	// AIQG (workload features, D1): the request's structure for the
	// deferred build — message headers and tool names, no text copied. The
	// vector itself is computed in the middleware's deferred emit.
	if s.workloadFX != nil && middleware.RoutingFromContext(r.Context()) != nil {
		middleware.StampWorkloadCapture(r.Context(), s.workloadFX.Capture(&req))
	}
	// AIQG (prompt-cache probe, P0 — docs/AIQG-PROMPT-CACHE-CONTROL.md §9):
	// hash of the tools+system span a vendor cache breakpoint would cover, so
	// the middleware can report whether it recurred inside a cache lifetime.
	// Measurement only — nothing derived from this reaches the vendor.
	//
	// Hashed pre-scan, alongside the other stamps. Redaction is deterministic
	// and content-derived (Gatekeeper/pkg/scan/redaction.go), so redact() is a
	// pure function: identical pre-scan prefixes stay identical post-scan, and
	// the reuse rate is preserved. The bias is one-directional and safe — a
	// placeholder strategy can map two *different* prefixes onto the same
	// redacted bytes (a real vendor hit this would score as a miss), so this
	// can only UNDER-count reuse, never inflate it.
	middleware.StampCachePrefixHash(r.Context(), cachePrefixHash(&req))

	// Gatekeeper: check bypass token
	scanBypassed := false
	if bypassToken := r.Header.Get("X-TAS-Scan-Bypass"); bypassToken != "" && s.bypassManager != nil {
		contentHash := "" // Could compute hash of messages if needed
		userID, valid := s.bypassManager.ValidateBypassToken(r.Context(), bypassToken, req.ID, contentHash)
		if valid {
			scanBypassed = true
			s.logger.WithFields(logrus.Fields{
				"request_id": req.ID,
				"user_id":    userID,
			}).Warn("Scan bypassed via token")
		}
	}

	// The findings an enforcing bundle's redact rules matched; set by the
	// inbound scan below and applied in the redaction step after it.
	var policyRedact, policyTokenize []scan.Finding

	// Gatekeeper: inbound scan
	if !scanBypassed && s.gatekeeper != nil && s.gatekeeperConfig != nil && s.gatekeeperConfig.Inbound.Enabled {
		meta := gatekeeper.ScanMeta{
			TenantID:  s.extractTenantID(r),
			RequestID: req.ID,
			UserID:    s.extractUserID(r),
			Source:    "llm_input",
		}

		inbound, err := s.gatekeeper.ScanInbound(r.Context(), req.Messages, meta)
		var result *pipeline.ProcessResult
		countable := []scan.Finding(nil)
		if inbound != nil {
			result = inbound.Result
			countable = inbound.Countable
			middleware.StampInboundScan(r.Context(), inbound.StoreUsed, inbound.Messages, inbound.Skipped, inbound.Hits, inbound.ScanMs)
			s.stampToolCallScan(r.Context(), inbound)
		}
		if err != nil {
			s.logger.WithError(err).WithField("request_id", req.ID).Error("Inbound scan failed")
			if !s.gatekeeperConfig.FailOpen {
				s.writeErrorCtx(w, r, http.StatusInternalServerError, "content scan failed")
				return
			}
		} else if s.gatekeeper.ShouldBlock(result, "inbound") {
			msg := gatekeeper.FormatBlockMessage(result, "Inbound")
			s.logger.WithField("request_id", req.ID).Warn(msg)
			s.writeErrorCtx(w, r, http.StatusForbidden, "request blocked by content policy")
			return
		}

		// Set scan status header
		if result != nil && result.ScanResult != nil {
			if len(result.ScanResult.Findings) == 0 {
				w.Header().Set("X-TAS-Scan-Status", "clean")
			} else {
				w.Header().Set("X-TAS-Scan-Status", "violations")
			}

			// AIQG: project Gatekeeper findings into per-severity
			// counts and stamp onto the routing sidecar. Drives the
			// CLEAR.Assurance score and the AssuranceSummary on the
			// emitted event. Empty counts still flip ScanRan true so
			// Assurance scores as Healthy=100 rather than nil. Also
			// computes per-NIST-AI-RMF-characteristic counts so the
			// Day-1 Report Trustworthiness section can break findings
			// down by characteristic, not just severity.
			counts := map[string]int{}
			nistCounts := map[string]int{}
			tagCounts := map[string]int{}
			// Per-finding audit detail alongside the counts. Gatekeeper already
			// produced all of this; the gateway used to discard it here, which
			// is why "why was this blocked?" was previously unanswerable beyond
			// "a rule fired somewhere".
			// Counts come from the COUNTABLE findings: with scan-once on, a
			// finding in content already counted on an earlier turn of this
			// tenant's conversation is not counted again (GK-5a). Blocking
			// above and enforcement below still see every finding.
			audit := make([]middleware.ScanFinding, 0, len(countable))
			for _, f := range countable {
				counts[string(f.Severity)]++
				nistCounts[middleware.MapPatternToNIST(f.PatternID)]++
				tagCounts[f.PatternID]++
				audit = append(audit, toScanFinding(f, middleware.GatekeeperDirectionInbound))
			}
			middleware.StampGatekeeperFindings(r.Context(), middleware.GatekeeperDirectionInbound, counts)
			middleware.StampNISTFindings(r.Context(), nistCounts)
			middleware.StampTagFindings(r.Context(), tagCounts)
			middleware.StampScanFindings(r.Context(), audit, events.MaxFindingsPerEvent)

			// Policy enforcement (step 8). Runs alongside the pre-existing
			// ShouldBlock above rather than replacing it: in observe mode
			// policy changes nothing and the existing controls keep operating
			// exactly as before, so adopting this feature cannot reduce
			// protection on a tenant that has not configured enforcement.
			if s.applyEnforcement(w, r, result.ScanResult.Findings, "inbound") {
				return
			}
			policyRedact, policyTokenize = policyRedactFindings(r.Context(), result.ScanResult.Findings)
		}

		// Assistant turns are not in the scan above, but a tokenize rule
		// restores values into them, so an enforcing bundle that replaces
		// content covers them too.
		if policyReplaces(r.Context()) {
			extra, err := s.gatekeeper.ScanAssistantTurns(r.Context(), req.Messages, meta)
			if err != nil {
				s.logger.WithError(err).WithField("request_id", req.ID).Error("Scan of assistant turns failed")
				if !s.gatekeeperConfig.FailOpen {
					s.writeErrorCtx(w, r, http.StatusInternalServerError, "content scan failed")
					return
				}
			}
			red, tok := policyRedactFindings(r.Context(), extra)
			policyRedact, policyTokenize = append(policyRedact, red...), append(policyTokenize, tok...)
		}
	}

	if (len(policyRedact) > 0 || len(policyTokenize) > 0) && s.gatekeeper != nil && s.gatekeeperConfig != nil {
		// Per-rule redaction (routing-decision.md step 8): an enforcing bundle's
		// `redact` rules mask what they matched, and only that, whether or not
		// gateway-wide redaction below is on. Unlike that path this one fails
		// CLOSED: the tenant asked for this content to be withheld. Skipped with
		// the scan on a valid bypass token, which yields no findings.
		//
		// A `tokenize` rule's matches get a reversible token in place of the
		// mask (tokenize.go); one that cannot be tokenized is masked. The
		// tokens are turned back into values only in the response written to
		// this caller.
		tokens, restore := s.tokenizer.mint(r.Context(), middleware.ResolvedTenantFromContext(r.Context()), policyTokenize)
		governed := append(append([]scan.Finding(nil), policyRedact...), policyTokenize...)
		redacted, n, err := s.gatekeeper.RedactFindings(req.Messages, governed, s.gatekeeperConfig.Redaction.Strategy, tokens)
		if err != nil {
			s.refuseUnredacted(w, r, governed)
			return
		}
		req.Messages = redacted
		middleware.StampRedaction(r.Context(), n)
		w.Header().Set("X-TAS-Redaction", "applied")
		tokenizeHeader(w, len(restore))
		r = r.WithContext(withRestorer(r.Context(), tokenvault.NewRestorer(restore)))
	}

	// Gatekeeper inbound REDACTION (G1, docs/AIQG-GATEKEEPER-INTEGRATION.md).
	// Runs after the block decision (a blocked request never reaches here) and
	// before reduction/routing, so req.Messages is redacted for everything
	// downstream — reduction measurement, routing, and the vendor call all see
	// the redacted content, and a later response cache would key on it.
	//
	// Default off (redaction is lossy). Fail-open: on a scan error we log and
	// send the original content — the same PII exposure as pre-G1, never a
	// dropped request. Deterministic strategy → the redacted prompt is byte-stable
	// (cache-safe).
	if !scanBypassed && s.gatekeeper != nil && s.gatekeeperConfig != nil && s.gatekeeperConfig.Redaction.Enabled {
		meta := gatekeeper.ScanMeta{
			TenantID:  s.extractTenantID(r),
			RequestID: req.ID,
			UserID:    s.extractUserID(r),
			Source:    "llm_input",
		}
		redacted, n, err := s.gatekeeper.RedactMessages(r.Context(), req.Messages, meta, s.gatekeeperConfig.Redaction.Strategy)
		if err != nil {
			s.logger.WithError(err).WithField("request_id", req.ID).Warn("Inbound redaction failed; sending original content")
		} else if n > 0 {
			req.Messages = redacted
			middleware.StampRedaction(r.Context(), n)
			w.Header().Set("X-TAS-Redaction", "applied")
		}
	}

	// AIQG payload-reduction (Plan #7 Phase 2/3). The effective reduction is
	// an applying experiment variant's reduction (Phase 3, takes precedence
	// and MUTATES the payload) or the bundle's resolved reduction (Phase 2,
	// shadow — measure only). Both run the real Gatekeeper extractor.
	red := expReduction
	if red == nil {
		red, _ = middleware.ResolvedReduction(r.Context())
	}
	if red.RunsExtractor() && s.gatekeeper != nil {
		promptBytes := messagesByteLen(req.Messages)
		if red.EligibleBySize(clear.TokensFromBytes(promptBytes)) {
			query := lastUserText(req.Messages)
			// Honor per-method relevance tuning (threshold / top-K); zero
			// fields fall back to the extractor's env defaults.
			var rel gatekeeper.RelevanceOverride
			if rs := red.Steps.Relevance; rs != nil {
				rel = gatekeeper.RelevanceOverride{Threshold: rs.Threshold, TopK: rs.TopK, Ratio: rs.TopKRatio}
			}
			// Phase 0 — cache-safety (AIQG_CACHE_SAFE_REDUCTION.md §6): the LLM
			// gateway is now READ-ONLY. It MEASURES reduction but never mutates
			// the payload. In-place per-turn reduction (applyReductionInline)
			// busted prompt caching by editing already-cached content every turn
			// with a query-dependent rule — so cheap 0.10× cache-reads flipped
			// back to full/creation rate and cost could rise while the metric
			// reported a saving. It's retired. Active *application* of reduction
			// moves to the MCP proxy, at the source, once (§2/§9.A). Both active-
			// and shadow-configured bundles now measure only (Mode="shadow"),
			// which is cache-safe (nothing is mutated) — the projected fields on
			// the event still carry the bundle's configured intent.
			if sampled := sampleHit(red.SampleRate); sampled {
				// Measure-only, concurrent with the vendor call → no client
				// latency and no cache impact.
				msgs := req.Messages
				parentCtx := context.WithoutCancel(r.Context())
				middleware.ExpectReductionMeasurement(parentCtx)
				go func() {
					mctx, cancel := context.WithTimeout(parentCtx, 20*time.Second)
					defer cancel()
					m, err := s.gatekeeper.MeasureReduction(mctx, msgs, query, rel)
					if err != nil || m == nil {
						middleware.StampReductionMeasurement(parentCtx, nil)
						return
					}
					middleware.StampReductionMeasurement(parentCtx, &events.ReductionMeasurement{
						Mode:                    "shadow",
						Sampled:                 true,
						OriginalBytes:           m.OriginalBytes,
						ExtractedBytes:          m.ExtractedBytes,
						SizeAfterRelevanceBytes: m.SizeAfterRelevanceBytes,
					})
				}()
			}
		}
	}

	// Route the request
	metadata, provider, err := s.router.Route(r.Context(), &req)
	if err != nil {
		s.writeErrorCtx(w, r, routingFailureStatus(err), fmt.Sprintf("Routing failed: %v", err))
		return
	}
	// Registry observability (epic #2, Phase 5): record an alias resolution or a
	// model fallback the router performed. Emitted here on the single primary
	// serving path (not the shadow judge/replay paths, which also call Route).
	recordRegistryResolution(metadata)

	// AIQG: stamp the chosen provider's name onto the routing sidecar.
	// Done here (not in router.Route) so AIQG plumbing stays in the
	// server/middleware layer and doesn't leak into the routing package.
	vendor := provider.GetProviderName()
	middleware.StampVendor(r.Context(), vendor)
	// The event records the model actually sent, not the one asked for, when
	// routing changed it (a fallback-chain tier entered before any attempt,
	// AIQG-149). requested_model keeps the caller's.
	if metadata.Model != "" {
		middleware.StampRoutedModel(r.Context(), metadata.Model)
	}

	// AIQG BYOK (Plan #14): resolve the effective upstream key for the routed
	// vendor and carry it on ctx for the provider to inject. Returns nil to
	// signal it already wrote a 402 (BYOK-only tenant with no stored key).
	if nr := s.applyBYOKKeyFor(w, r, vendor, metadata.KeyProvider); nr == nil {
		return
	} else {
		r = nr
	}

	// AIQG C1 exact-match response cache (docs/AIQG-CACHING.md §2). Checked after
	// routing so the key carries the resolved vendor, but before the vendor call —
	// a hit skips that 1–5s call entirely (the whole latency win). Routing itself
	// is in-memory selection, not a network call. On a miss we stash the store
	// intent so the completion handler persists the post-outbound-scan response.
	if r = s.maybeServeFromCache(w, r, &req, vendor); r == nil {
		return // hit: cached response already written
	}

	// Handle streaming vs non-streaming with retry/fallback support
	if req.Stream {
		s.handleStreamingCompletion(w, r, &req, provider, metadata)
	} else {
		s.handleNonStreamingCompletion(w, r, &req, provider, metadata)
	}
}

// bearerKey strips a leading "Bearer " (case-insensitive) so a raw vendor key
// reaches the provider SDK, which adds its own auth scheme.
func bearerKey(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	return s
}

// applyBYOKKey resolves the effective upstream vendor key for the routed vendor
// (Plan #14) and returns a request carrying it on ctx for the provider to
// inject. Precedence: per-request customer key (TAS-Upstream-Authorization, then
// the raw Authorization) > the tenant's stored credential > the TAS shared key
// (fallback, only when the tenant allows it). Returns nil after writing a 402
// when a BYOK-only tenant has no key for the vendor. A no-op (returns r
// unchanged) outside AIQG mode or when the resolver isn't wired — so non-BYOK
// traffic is unaffected and the provider falls back to its configured key.
func (s *Server) applyBYOKKey(w http.ResponseWriter, r *http.Request, vendor string) *http.Request {
	return s.applyBYOKKeyFor(w, r, vendor, "")
}

// applyBYOKKeyFor is applyBYOKKey for a routed completion. keyProvider names
// the provider routing aimed the request at when it then moved it elsewhere
// (RouterMetadata.KeyProvider): an unusable pin, a denied vendor, an open
// breaker. A per-request customer key was sent for THAT provider, so it is
// bound there and the provider actually called gets its own key decision,
// exactly as a fallback provider does (#291, AIQG-149). Empty = vendor.
func (s *Server) applyBYOKKeyFor(w http.ResponseWriter, r *http.Request, vendor, keyProvider string) *http.Request {
	ctx := r.Context()
	tenant := middleware.ResolvedTenantFromContext(ctx)
	if tenant == "" || s.credResolver == nil {
		return r // non-AIQG, or BYOK not configured
	}

	// 1. Explicit per-request customer key wins (the never-store path stays
	//    first-class). ONLY the deliberate TAS-Upstream-Authorization signal —
	//    NOT the raw Authorization header, which historically was required by
	//    the gate but never forwarded, so clients may send a placeholder there;
	//    injecting that would break them. Raw Authorization stays ignored → TAS
	//    key, exactly as today. The key is bound to the routed provider's name,
	//    so a later fallback to another provider never sends it there.
	if perReq := bearerKey(vendorUpstreamKey(ctx)); perReq != "" {
		if keyProvider == "" || keyProvider == vendor {
			middleware.StampCredentialSource(ctx, "upstream_header", "")
			return r.WithContext(upstreamkey.With(ctx, vendor, perReq))
		}
		// Moved off the provider the key is for. Bound to that provider, the
		// customer's key can never reach this one; resolve this one's own.
		ctx = upstreamkey.With(ctx, keyProvider, perReq)
		nctx, d := s.keyForFallback(ctx, vendor)
		if d.refused {
			s.writeErrorCtx(w, r, http.StatusPaymentRequired,
				fmt.Sprintf("provider_key_required: this request was routed to %s, and the account has no stored %s credential and shared-key fallback is disabled", vendor, vendor))
			return nil
		}
		middleware.StampCredentialSource(ctx, d.source, d.credentialID)
		return r.WithContext(nctx)
	}

	// 2 + 3. Stored credential for (tenant, vendor), else the shared key when
	//        the tenant allows it.
	nctx, d := s.resolveStoredKey(ctx, tenant, vendor)
	if d.refused {
		s.writeErrorCtx(w, r, http.StatusPaymentRequired,
			fmt.Sprintf("provider_key_required: no stored %s credential for this account and shared-key fallback is disabled", vendor))
		return nil
	}
	middleware.StampCredentialSource(ctx, d.source, d.credentialID)
	return r.WithContext(nctx)
}

// vendorUpstreamKey reads the customer-supplied TAS-Upstream-Authorization from
// the parsed AIQG headers on ctx, or "" when absent.
func vendorUpstreamKey(ctx context.Context) string {
	if h, ok := middleware.FromContext(ctx); ok {
		return h.UpstreamAuthorization
	}
	return ""
}

// maybeServeFromCache runs the C1 cache lookup. It returns nil when it served a
// hit (the caller must stop); otherwise it returns the request to continue with,
// possibly carrying a store-intent context on a cacheable miss. All branches are
// no-ops when the cache is disabled, so non-AIQG traffic is unaffected.
func (s *Server) maybeServeFromCache(w http.ResponseWriter, r *http.Request, req *types.ChatRequest, vendor string) *http.Request {
	if s.respCache == nil || !s.respCacheCfg.Enabled {
		return r
	}
	d := responsecache.Decide(req, s.respCacheCfg, r.Header.Get("TAS-Cache"))
	if d.Bypass {
		middleware.StampCacheState(r.Context(), "bypass")
		return r
	}
	if !d.Cacheable {
		return r
	}
	// Experiment interaction (docs/AIQG-CACHING.md §7, C3). By default an
	// experiment-claimed request bypasses the cache so each variant's measurement
	// reflects real variant calls. When InExperiments is opted in, cache instead
	// but fold the variant into the key so variant A and B never share an entry;
	// the dashboard's per-variant queries then exclude cache hits from the verdict.
	variant := ""
	if rt := middleware.RoutingFromContext(r.Context()); rt != nil {
		if snap := rt.Snapshot(); snap.ExperimentID != "" {
			if !s.respCacheCfg.InExperiments {
				middleware.StampCacheState(r.Context(), "bypass")
				return r
			}
			variant = snap.ExperimentID + ":" + snap.ExperimentVariant
		}
	}

	tenantID := s.extractTenantID(r)
	// Per-tenant overrides (nil-safe: no resolver / no row → global defaults).
	cc := s.cacheCfgResolver.ForTenant(r.Context(), tenantID)
	exactEnabled := cc.ExactEnabled(s.respCacheCfg.Enabled)

	hash := responsecache.KeyHash(tenantID, vendor, req, events.ScoringVersion, variant)
	middleware.StampCacheKeyHash(r.Context(), hash)

	// C1 exact-match lookup — skipped when this tenant has disabled the exact
	// cache (per-tenant override); the request then flows to the semantic path.
	if exactEnabled {
		if entry, ok, err := s.respCache.Get(r.Context(), tenantID, hash); err != nil {
			s.logger.WithError(err).WithField("request_id", req.ID).Warn("response cache lookup failed; treating as miss")
		} else if ok {
			// Stamp before writing: writeCachedResponse calls WriteHeader, which
			// flushes headers, so X-TAS-Cache must be set inside it (before the flush).
			if s.writeCachedResponse(w, r, entry) {
				middleware.StampCacheState(r.Context(), "hit")
				// C2: record the avoided cost — what the vendor call would have billed,
				// priced from the cached entry's token counts (docs/AIQG-CACHING.md §6).
				cost, _ := clear.DollarCost(vendor, entry.Model, entry.PromptTokens, entry.CompletionTokens)
				middleware.StampCacheSavings(r.Context(), entry.PromptTokens, entry.CompletionTokens, cost)
				return nil
			}
			// A corrupt/undecodable entry falls through to a live call.
		}
	}

	// C4 (L0→L1) on the exact-match miss. A serve-enabled tenant gets a SYNCHRONOUS
	// semantic-hit serve; everyone else takes the async, log-only shadow path.
	// This MUST run before stamping "miss": StampCacheState is first-write-wins, so
	// a served hit stamps cache_state=semantic_hit itself and a premature "miss"
	// here would win and hide the hit from the event stream (§13 reporting).
	if s.maybeServeSemantic(w, r, req, tenantID, vendor, cc) {
		return nil
	}
	middleware.StampCacheState(r.Context(), "miss")
	ctx := s.runSemanticShadow(r.Context(), req, tenantID, hash, cc)
	if !exactEnabled {
		return r.WithContext(ctx) // C1 store also disabled for this tenant
	}
	return r.WithContext(responsecache.WithPending(ctx, tenantID, hash))
}

// runSemanticShadow starts the C4 semantic cascade for a C1 exact-miss. The
// prompt + scope are computed synchronously and stashed for the store; the
// embed+search+L2 lookup runs async (off the request latency path) and logs what
// WOULD have hit. Returns ctx carrying the store intent. No-op when disabled.
func (s *Server) runSemanticShadow(ctx context.Context, req *types.ChatRequest, tenantID, key string, cc *cacheconfig.Config) context.Context {
	if s.semCache == nil || !cc.SemanticEnabled(s.semGlobalEnabled) {
		return ctx
	}
	prompt := lastUserText(req.Messages) // the question is the semantic key
	if prompt == "" {
		return ctx
	}
	scope := semcache.Scope{TenantID: tenantID, Model: req.Model, ScoringVersion: events.ScoringVersion}
	// Per-tenant threshold; shadow is forced on here (this is the log-only path —
	// a serve-enabled tenant was already handled synchronously in maybeServeSemantic).
	minSim := cc.SemanticMinSimilarity(s.semGlobalMinSim)
	shadow := true

	lctx := context.WithoutCancel(ctx)
	reqID, model := req.ID, req.Model
	go func() {
		cctx, cancel := context.WithTimeout(lctx, 15*time.Second)
		defer cancel()
		out := s.semCache.LookupWithOptions(cctx, scope, prompt, semcache.LookupOptions{Shadow: &shadow, MinSimilarity: &minSim})
		recordSemCacheOutcome(out)
		switch out.State {
		case semcache.StateShadowHit, semcache.StateSemanticHit:
			s.logger.WithFields(logrus.Fields{
				"event": "aiqg.semcache.shadow", "state": out.State,
				"similarity": out.Similarity, "threshold": out.Threshold,
				"tenant_id": tenantID, "model": model, "request_id": reqID,
			}).Info("aiqg semantic shadow: WOULD-HIT (serving nothing)")
		case semcache.StateMiss:
			if out.Similarity > 0 { // a candidate existed but L2 rejected it — calibration signal
				s.logger.WithFields(logrus.Fields{
					"event": "aiqg.semcache.shadow", "state": "miss",
					"similarity": out.Similarity, "reject_reason": out.RejectReason,
					"tenant_id": tenantID, "model": model, "request_id": reqID,
				}).Info("aiqg semantic shadow: near-miss rejected by L2")
			}
		}
		// L3 judge (§5, §14.1): off-path, opt-in. Sample would-hits (FPR ground
		// truth) and L2-rejected near-misses (L2 precision) in the danger band and
		// enqueue them for the async grader; Enqueue never blocks and drops when
		// the queue is full, so this cannot slow the shadow goroutine.
		s.enqueueForJudge(scope, prompt, out, cc)
	}()
	return semcache.WithPending(ctx, &semcache.Pending{Scope: scope, Key: key, Prompt: prompt})
}

// storeSemantic indexes a produced response for future semantic hits. Async
// (embedding is a network call) and best-effort. No-op unless the lookup stashed
// a pending intent and the response is cacheable.
func (s *Server) storeSemantic(r *http.Request, resp *types.ChatResponse) {
	if s.semCache == nil {
		return
	}
	p, ok := semcache.PendingFromContext(r.Context())
	if !ok || !responsecache.ResponseCacheable(resp) {
		return
	}
	body, err := json.Marshal(resp)
	if err != nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := s.semCache.Store(cctx, p.Scope, p.Key, p.Prompt, body, 0); err != nil {
			s.logger.WithError(err).WithField("request_id", resp.ID).Warn("aiqg semantic cache store failed")
		}
	}()
}

// writeCachedResponse writes a stored response to the client. Returns false
// (without writing) if the entry can't be decoded, so the caller falls through
// to a live vendor call. A hit deliberately does NOT stamp vendor token usage:
// the vendor wasn't called, so cost/latency accounting stays ~0 (§6), and the
// cache_state=hit split lets dashboards surface the saving explicitly.
func (s *Server) writeCachedResponse(w http.ResponseWriter, r *http.Request, entry *responsecache.Entry) bool {
	_, ok := writeRawCachedResponse(w, r, entry.Response, "hit")
	return ok
}

// writeRawCachedResponse writes a stored response body to the client, setting the
// X-TAS-Cache header (its value distinguishes an exact "hit" from a "semantic_hit"
// — the header must precede WriteHeader, which flushes headers). It returns the
// decoded response (so the caller can read Usage for savings) and false when the
// body can't be decoded, so the caller falls through to a live vendor call.
func writeRawCachedResponse(w http.ResponseWriter, r *http.Request, body []byte, cacheHeader string) (*types.ChatResponse, bool) {
	var resp types.ChatResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-TAS-Cache", cacheHeader)
	w.WriteHeader(http.StatusOK)
	// Render in the request's wire shape — a /v1/messages or /v1/responses hit
	// must serve that shape, not the stored OpenAI-shaped body. A cached body
	// holds tokens, never values; the caller's copy gets the values back.
	out := restoreResponse(r.Context(), &resp)
	switch fmtOf(r) {
	case responseFormatAnthropic:
		_ = json.NewEncoder(w).Encode(chatResponseToAnthropic(out))
	case responseFormatResponses:
		_ = json.NewEncoder(w).Encode(chatResponseToResponses(out))
	default:
		_ = json.NewEncoder(w).Encode(out)
	}
	return &resp, true
}

// maybeServeSemantic serves a C4 semantic hit when the tenant is serve-enabled
// (Semantic.Enabled && !Shadow). Returns true when it served (caller stops).
// Unlike the shadow path, this runs the cascade SYNCHRONOUSLY — serving puts
// the ~30ms embed+search on the request path, which the design (§6) accepts.
// Reaches here only on a C1 exact miss, so the request is already C1-eligible
// (deterministic, non-streaming, no tools — inherited from responsecache.Decide).
func (s *Server) maybeServeSemantic(w http.ResponseWriter, r *http.Request, req *types.ChatRequest, tenantID, vendor string, cc *cacheconfig.Config) bool {
	if s.semCache == nil || !cc.SemanticEnabled(s.semGlobalEnabled) {
		return false
	}
	if cc.SemanticShadow(s.semGlobalShadow) {
		return false // shadow tenants take the async, log-only path
	}
	prompt := lastUserText(req.Messages)
	if prompt == "" {
		return false
	}
	scope := semcache.Scope{TenantID: tenantID, Model: req.Model, ScoringVersion: events.ScoringVersion}
	minSim := cc.SemanticMinSimilarity(s.semGlobalMinSim)
	serve := false // Shadow=false → a passing L2 candidate is a semantic_hit
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out := s.semCache.LookupWithOptions(ctx, scope, prompt, semcache.LookupOptions{Shadow: &serve, MinSimilarity: &minSim})
	recordSemCacheOutcome(out)
	if out.State != semcache.StateSemanticHit || out.Entry == nil {
		// Not a hit — hand the near-miss/would-hit to the judge (FPR signal) and
		// let the caller fall through to a live vendor call + store.
		s.enqueueForJudge(scope, prompt, out, cc)
		return false
	}
	resp, ok := writeRawCachedResponse(w, r, out.Entry.Response, semcache.StateSemanticHit)
	if !ok {
		return false // corrupt entry → fall through to a live call
	}
	middleware.StampCacheState(r.Context(), semcache.StateSemanticHit)
	middleware.StampCacheSemantic(r.Context(), out.Similarity, out.Threshold)
	// Savings — a probabilistic saving, reported separately from exact hits (§13).
	if resp.Usage != nil {
		cost, _ := clear.DollarCost(vendor, out.Entry.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		middleware.StampCacheSavings(r.Context(), resp.Usage.PromptTokens, resp.Usage.CompletionTokens, cost)
	}
	// Grade served hits too — that is the sampled-FPR ground truth (§14.1).
	s.enqueueForJudge(scope, prompt, out, cc)
	return true
}

// extractTenantID extracts tenant ID from request context or headers. In AIQG
// mode the tenant is resolved from the Path-A token (not security.GetAuthInfo),
// so that resolution wins — otherwise the response caches would namespace every
// AIQG tenant's entries under one empty-tenant key (a cross-tenant leak).
func (s *Server) extractTenantID(r *http.Request) string {
	if tid := middleware.ResolvedTenantFromContext(r.Context()); tid != "" {
		return tid
	}
	if authInfo, ok := security.GetAuthInfo(r.Context()); ok && authInfo.Metadata != nil {
		if tid, exists := authInfo.Metadata["tenant_id"]; exists {
			return tid
		}
	}
	return r.Header.Get("X-Tenant-ID")
}

// extractUserID extracts user ID from request context or headers.
func (s *Server) extractUserID(r *http.Request) string {
	if authInfo, ok := security.GetAuthInfo(r.Context()); ok {
		return authInfo.UserID
	}
	return r.Header.Get("X-User-ID")
}

// handleCompletion handles legacy OpenAI completion requests (maps to chat completion)
func (s *Server) handleCompletion(w http.ResponseWriter, r *http.Request) {
	// For simplicity, redirect to chat completion
	// In production, you'd implement proper completion endpoint
	s.handleChatCompletion(w, r)
}

// handleMessages (Anthropic Messages API) is implemented in
// anthropic_messages.go — it translates the native Anthropic request/response
// wire shapes at the boundary and reuses the shared completion pipeline.

// upstreamFailure classifies a provider error for the caller and records the
// vendor's own account of it on the routing sidecar.
//
// AIQG-50, three defects in one failure. The event carried no error detail; the
// one log line that named the cause could not be joined to it; and a
// DETERMINISTIC vendor 400 was returned as `HTTP 500 ... This is a server-side
// issue, usually temporary -- try again in a moment`. That last one is not
// cosmetic: retrying an identical invalid_request fails identically, and the
// advice invites exactly the retry loop that was observed burning $1.68 over 11
// attempts.
//
// So a vendor 4xx becomes a 4xx with the vendor's reason attached, and only a
// genuinely retryable failure keeps the retryable wording. 408 and 429 stay
// retryable because they are the two 4xx that mean "later, not never".
func (s *Server) upstreamFailure(r *http.Request, err error, prefix string) (status int, message string) {
	// A route rule's limits refused the request before any vendor saw it and
	// no tier could fit it. That is the caller's request being too large for
	// every permitted target: a 400 naming the window and overage, not a 500.
	var lb errLimitBreach
	if errors.As(err, &lb) {
		return http.StatusBadRequest, lb.b.Error()
	}
	var ue *types.UpstreamError
	if !errors.As(err, &ue) || ue.Status == 0 {
		// No vendor verdict to relay -- a dial failure, a cancellation, or a
		// gateway bug. 500 is the honest answer.
		return http.StatusInternalServerError, fmt.Sprintf("%s: %v", prefix, err)
	}
	middleware.StampVendorError(r.Context(), ue.Status, ue.Type, ue.Message)
	if ue.Status >= 400 && ue.Status < 500 {
		// Relayed verbatim, including the vendor's own wording: it names the
		// cause far better than anything we could synthesise, and the whole
		// finding was that the cause was being discarded.
		return ue.Status, ue.Message
	}
	return http.StatusBadGateway, ue.Message
}

// setRouterMetadataHeaders publishes the router's routing decision as
// X-TAS-Router-* response headers. This replaces the historical practice of
// injecting a synthetic first SSE chunk carrying router_metadata, which broke
// strict OpenAI SDK stream parsers: that chunk serialized "choices":null plus
// an unexpected router_metadata field. Any TAS client that wants the routing
// decision reads these headers; a stock OpenAI/Anthropic SDK ignores them and
// sees a clean, spec-faithful stream. Must be called before WriteHeader.
func setRouterMetadataHeaders(w http.ResponseWriter, metadata *types.RouterMetadata) {
	if metadata == nil {
		return
	}
	h := w.Header()
	if metadata.Provider != "" {
		h.Set("X-TAS-Router-Provider", metadata.Provider)
	}
	if metadata.Model != "" {
		h.Set("X-TAS-Router-Model", metadata.Model)
	}
	if metadata.RequestID != "" {
		h.Set("X-TAS-Router-Request-Id", metadata.RequestID)
	}
	h.Set("X-TAS-Router-Attempt-Count", strconv.Itoa(metadata.AttemptCount))
	if metadata.FallbackUsed {
		h.Set("X-TAS-Router-Fallback-Used", "true")
	}
	if metadata.EstimatedCost > 0 {
		h.Set("X-TAS-Router-Estimated-Cost", strconv.FormatFloat(metadata.EstimatedCost, 'f', -1, 64))
	}
}

// streamChunks pumps the provider's chunk channel to the wire-format encoder,
// stamping AIQG token-usage + finish_reason metadata as it goes.
//
// A terminal error frame (chunk.Error != nil — a vendor death or upstream break
// mid-stream) is turned into a wire-level error event via enc.writeError, and
// finish_reason is stamped "error" so the AIQG event (and CLEAR efficacy) records
// a failure rather than reading a truncated stream as a clean completion. On the
// error path done() is NOT called — the error event is terminal. Shared by both
// streaming handlers so the two dialects and both stay in lockstep.
//
// It also assembles the response text into a capped streamBuffer and returns it
// (Plan #17a T2 Phase 1), because a streamed response otherwise leaves no text
// anywhere for the quality layer to read. Returns nil when buffering is
// switched off. Appending to the buffer is a few bytes of copy per chunk on a
// goroutine that is already writing to the wire, so it adds nothing the caller
// can feel.
func (s *Server) streamChunks(ctx context.Context, enc streamEncoder, chunks <-chan *types.ChatChunk, provider, model string) *streamBuffer {
	failed := false
	// sawContent: did any chunk carry something the caller could use?
	//
	// The streamBuffer cannot answer this -- it holds TEXT only, and a
	// tool-only turn legitimately has none (47 of 102 measured dogfood turns
	// finished tool_use). So text, tool calls and reasoning all count, and
	// reasoning counts deliberately: a thinking-only stream is strange but it
	// is not nothing, and a false failure is worse than a missed one.
	sawContent := false
	var lastUsage *types.Usage
	var madeCalls streamToolCalls
	// A negative cap means "do not buffer", which returns streaming to being
	// invisible to the judge — a deliberate break-glass, counted as an
	// exclusion rather than left silent.
	var buf *streamBuffer
	//
	// s.config.AIQG is nil whenever AIQG is disabled (ToAIQGServerConfig
	// returns nil), and dereferencing it here panicked EVERY streaming request
	// on a non-AIQG gateway. Production never saw it because both deployments
	// run with AIQG on; the first end-to-end streaming test without AIQG did.
	aiqgCfg := (*AIQGServerConfig)(nil)
	if s.config != nil {
		aiqgCfg = s.config.AIQG
	}
	if aiqgCfg == nil || aiqgCfg.StreamBufferMaxBytes >= 0 {
		max := defaultStreamBufferMaxBytes
		if aiqgCfg != nil {
			max = aiqgCfg.StreamBufferMaxBytes
		}
		buf = newStreamBuffer(max)
	}
	for chunk := range chunks {
		if chunk.Error != nil {
			buf.markIncomplete()
			middleware.StampFinishReason(ctx, "error")
			// The event would otherwise record this as a SUCCESS: the SSE
			// headers and a 200 went out before the first chunk, so
			// StatusFromHTTP(200) says success and only finish_reason hinted
			// otherwise. A failed stream must not feed CLEAR Reliability as a
			// clean completion.
			middleware.StampOutcome(ctx, events.StatusVendorError)
			middleware.StampVendorError(ctx, chunk.Error.UpstreamStatus, chunk.Error.Type, chunk.Error.Message)
			// Error, not Warn. A terminal failure that logs below error level
			// is invisible to the first query anyone runs in an incident --
			// the AIQG-50 defect, surviving on the streaming path because that
			// fix was applied to the event emitter rather than here.
			s.logger.WithField("provider", provider).
				WithField("detail", chunk.Error.Message).
				WithField("upstream_status", chunk.Error.UpstreamStatus).
				WithField("error_type", chunk.Error.Type).
				Error("streaming completion failed mid-stream")
			enc.writeError(chunk.Error)
			failed = true
			break
		}
		if chunk.Usage != nil {
			middleware.StampTokenUsage(ctx, chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.CacheCreationTokens, chunk.Usage.CacheReadTokens)
			lastUsage = chunk.Usage
			buf.setUsage(chunk.Usage)
		}
		for _, c := range chunk.Choices {
			if c.Delta != nil {
				if t, ok := c.Delta.Content.(string); ok && t != "" {
					sawContent = true
				}
				if len(c.Delta.ToolCalls) > 0 || len(c.Delta.Reasoning) > 0 {
					sawContent = true
				}
				// Assembled whatever the tracker's switch: the workload
				// features read the called names too. Ids and names only.
				for _, tc := range c.Delta.ToolCalls {
					madeCalls.add(tc)
				}
			}
		}
		for _, c := range chunk.Choices {
			if c.FinishReason != "" {
				middleware.StampFinishReason(ctx, c.FinishReason)
				break
			}
		}
		// Buffer BEFORE writing the chunk out, so a panic in the encoder
		// cannot leave the buffer disagreeing with what the caller received.
		buf.append(chunk)
		enc.writeChunk(chunk)
	}
	if !failed {
		enc.done()
		// AIQG (Plan #22 T.5): the calls this stream made. A failed stream
		// made none the client could act on.
		if s.toolCalls != nil {
			middleware.StampToolCallsMade(ctx, madeCalls.calls)
		}
		middleware.StampCalledToolNames(ctx, madeCalls.names())
	}
	// A stream that ended CLEANLY having produced nothing is a failure, and
	// until now it was recorded as a success (AIQG-56). Measured on real
	// dogfood traffic: 5 of 102 turns, every one `status: success`,
	// `clear_reliability: 100`, and `clear_efficacy` NULL -- so a turn that
	// delivered nothing was invisible to the quality gate AND flattered the
	// efficacy average by 4 points by being skipped rather than scored.
	//
	// #263 only covers a vendor ERROR FRAME. This path has no frame at all:
	// the vendor answered in ~1.5s, sent 2-11 chunks of nothing over 45-60s,
	// and closed normally.
	//
	// finish_reason "error" is deliberate rather than new vocabulary --
	// pkg/clear/efficacy.go already scores it 0 "undiluted, so a broken stream
	// is not read as efficacious", which is exactly the verdict wanted. Being
	// first-NON-EMPTY-wins, it lands only when the vendor reported no reason,
	// so a vendor-reported outcome is never overwritten.
	if !failed && !sawContent {
		buf.markIncomplete()
		middleware.StampFinishReason(ctx, "error")
		middleware.StampOutcome(ctx, events.StatusVendorError)
		routermetrics.StreamEmptyTotal.WithLabelValues(provider, model).Inc()
		s.logger.WithField("provider", provider).
			WithField("model", model).
			Error("streamed completion produced no content")
	}
	// #171: streaming must feed tokens/cost too, or llm_router_cost_total
	// under-reports by the streaming share on a gateway whose purpose is cost
	// attribution — requests_total counts streams, cost_total did not. Same
	// numbers as the AIQG token stamp and the billing record, so they cannot
	// disagree. Recorded even on a truncated stream: those tokens were generated
	// and billed.
	if lastUsage != nil {
		routermetrics.ObserveTokens(provider, lastUsage.PromptTokens, lastUsage.CompletionTokens)
		if cost, ok := clear.DollarCost(provider, model, lastUsage.PromptTokens, lastUsage.CompletionTokens); ok {
			routermetrics.ObserveCost(provider, model, cost)
		}
	}
	return buf
}

// handleNonStreamingCompletion serves a buffered completion. Execution —
// retry, route-rule limits and failover chain, request fallback, affinity —
// is execute's (fallback.go), shared with the streaming handler.
func (s *Server) handleNonStreamingCompletion(w http.ResponseWriter, r *http.Request, req *types.ChatRequest, initialProvider providers.LLMProvider, metadata *types.RouterMetadata) {
	resp, err := execute(s, r, req, initialProvider, metadata, s.bufferedAttempts())
	if err != nil {
		status, message := s.upstreamFailure(r, err, "Completion failed")
		s.logger.WithError(err).
			WithField("provider", metadata.Provider).
			WithField("returned_status", status).
			Error("All completion attempts failed")
		routermetrics.ErrorsTotal.WithLabelValues(metadata.Provider, "completion_failed").Inc()
		s.writeErrorCtx(w, r, status, message)
		return
	}

	// Gatekeeper: outbound scan (non-streaming only)
	if s.gatekeeper != nil && s.gatekeeperConfig != nil && s.gatekeeperConfig.Outbound.Enabled {
		responseContent := extractResponseContent(resp)
		if responseContent != "" {
			meta := gatekeeper.ScanMeta{
				TenantID:  s.extractTenantID(r),
				RequestID: req.ID,
				UserID:    s.extractUserID(r),
				Source:    "llm_output",
			}

			result, scanErr := s.gatekeeper.ScanResponse(r.Context(), responseContent, meta)
			if scanErr != nil {
				s.logger.WithError(scanErr).WithField("request_id", req.ID).Error("Outbound scan failed")
				if !s.gatekeeperConfig.FailOpen {
					s.writeErrorCtx(w, r, http.StatusInternalServerError, "response content scan failed")
					return
				}
			} else if s.gatekeeper.ShouldBlock(result, "outbound") {
				msg := gatekeeper.FormatBlockMessage(result, "Outbound")
				s.logger.WithField("request_id", req.ID).Warn(msg)
				// This return is upstream of maybeJudge, so a blocked response
				// is never judged. That removes the worst-scoring responses
				// from the judged population preferentially, which flatters
				// every judge aggregate — count it so the bias is measurable
				// rather than invisible (#184).
				metrics.JudgeExcludedTotal.WithLabelValues(metrics.JudgeExcludedBlocked).Inc()
				s.writeErrorCtx(w, r, http.StatusForbidden, "response blocked by content policy")
				return
			}

			// AIQG: project outbound findings to per-severity counts
			// and stamp on the routing sidecar. Same pattern as the
			// inbound stamp in handleChatCompletion. Empty counts
			// still stamp so the outbound side participates in the
			// AssuranceSummary even on a clean scan. Per-NIST-
			// characteristic counts get stamped alongside, summed
			// with any inbound NIST counts already on the snapshot.
			if result != nil && result.ScanResult != nil {
				counts := map[string]int{}
				nistCounts := map[string]int{}
				tagCounts := map[string]int{}
				for _, f := range result.ScanResult.Findings {
					counts[string(f.Severity)]++
					nistCounts[middleware.MapPatternToNIST(f.PatternID)]++
					tagCounts[f.PatternID]++
				}
				middleware.StampGatekeeperFindings(r.Context(), middleware.GatekeeperDirectionOutbound, counts)
				middleware.StampNISTFindings(r.Context(), nistCounts)
				middleware.StampTagFindings(r.Context(), tagCounts)
			}
		}
	}

	// AIQG: stamp the vendor-reported token usage + finish_reason
	// (same as the non-retry path) so the response event carries
	// TokenAccounting + Cost + Efficacy scores.
	if resp.Usage != nil {
		middleware.StampTokenUsage(r.Context(), resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.CacheCreationTokens, resp.Usage.CacheReadTokens)
		// Same numbers the spend record uses, so the metric and the billing
		// record cannot disagree.
		routermetrics.ObserveTokens(metadata.Provider, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		if cost, ok := clear.DollarCost(metadata.Provider, resp.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens); ok {
			routermetrics.ObserveCost(metadata.Provider, resp.Model, cost)
		}
	}
	if len(resp.Choices) > 0 {
		middleware.StampFinishReason(r.Context(), resp.Choices[0].FinishReason)
		// AIQG (linked tier): tool_call_ids this response served, so a later
		// request echoing them links back to this step.
		middleware.StampServedToolCalls(r.Context(), servedToolCallIDs(resp))
		s.stampToolCallsMade(r.Context(), resp)
		middleware.StampCalledToolNames(r.Context(), calledToolNames(resp))
		// AIQG (prefix-chaining tier): hash of the conversation state this
		// response leaves, so a later request re-sending it as prefix links
		// to this turn's conversation.
		middleware.StampStateHash(r.Context(), conversationStateHash(req, resp))
	}
	if metadata != nil {
		middleware.StampRetryMetadata(r.Context(), metadata.AttemptCount, metadata.FallbackUsed)
	}

	// AIQG LLM-as-judge (§6.6): fire a sampled, async quality score off the
	// hot path. No-op when judging is disabled / unsampled / not AIQG.
	s.judge.maybeJudge(r.Context(), w, req, resp)
	// Content topic (Plan #24 1b): hand the exchange to the label worker.
	// Asynchronous and bounded; never waits on Kafka.
	s.content.maybePublish(r.Context(), w, req, resp)

	// AIQG C1: store the post-outbound-scan response for the next equivalent
	// request. Runs before RouterMetadata is attached so the cached body carries
	// no request-specific routing info. No-op unless the lookup marked this a
	// cacheable miss (PendingFromContext) and the produced response is itself
	// cacheable (no tool calls).
	//
	// Not when a fallback served it: the cache key carries the ROUTED vendor
	// and the requested model, so storing another provider's (or a chain
	// tier's different model's) answer under it would serve that answer to
	// every later request for the original target as if it came from there.
	if !metadata.FallbackUsed {
		s.maybeStoreInCache(r, resp)
		// C4: index the response for future semantic hits (async, best-effort).
		s.storeSemantic(r, resp)
	}

	// Add routing metadata to response
	resp.RouterMetadata = metadata

	s.writeChatResponse(w, r, resp)
}

// stripReasoningForCache returns a shallow copy of resp with every thinking
// block removed, for storage only (RT-7).
//
// A thinking block's signature is bound to the conversation that produced it,
// and a cache hit serves it to a DIFFERENT one by definition -- the key is the
// request, so the same prompt in a new conversation is exactly the hit case. A
// client that replays a block carrying a foreign signature gets a 400 on its
// next turn, which looks like a client bug and is not. The reasoning is also
// worthless on a hit: it is reasoning produced in a context this caller was
// never part of. The answer caches; the thinking does not.
//
// The caller's own response is left untouched, because it is still on its way
// to the client with its reasoning intact.
func stripReasoningForCache(resp *types.ChatResponse) *types.ChatResponse {
	if resp == nil {
		return nil
	}
	cached := *resp
	if len(cached.Choices) > 0 {
		choices := make([]types.Choice, len(cached.Choices))
		copy(choices, cached.Choices)
		for i := range choices {
			choices[i].Message.Reasoning = nil
		}
		cached.Choices = choices
	}
	return &cached
}

// maybeStoreInCache persists a produced response under the key stamped at lookup
// time. Best-effort and off the client's latency path: a store failure is logged
// and swallowed. Skips responses over MaxBodyBytes and any response carrying tool
// calls (ResponseCacheable).
func (s *Server) maybeStoreInCache(r *http.Request, resp *types.ChatResponse) {
	if s.respCache == nil || !s.respCacheCfg.Enabled {
		return
	}
	p, ok := responsecache.PendingFromContext(r.Context())
	if !ok || !responsecache.ResponseCacheable(resp) {
		return
	}
	body, err := json.Marshal(stripReasoningForCache(resp))
	if err != nil {
		return
	}
	if s.respCacheCfg.MaxBodyBytes > 0 && len(body) > s.respCacheCfg.MaxBodyBytes {
		return
	}
	entry := &responsecache.Entry{
		Response:       body,
		Model:          resp.Model,
		ScoringVersion: events.ScoringVersion,
		StoredAtUnix:   time.Now().Unix(),
	}
	if rt := middleware.RoutingFromContext(r.Context()); rt != nil {
		entry.Vendor = rt.Snapshot().Vendor // debug aid; vendor is already folded into the key
	}
	if resp.Usage != nil {
		entry.PromptTokens = resp.Usage.PromptTokens
		entry.CompletionTokens = resp.Usage.CompletionTokens
	}
	if err := s.respCache.Set(r.Context(), p.TenantID, p.Hash, entry, s.respCacheCfg.TTL); err != nil {
		s.logger.WithError(err).WithField("request_id", resp.ID).Warn("response cache store failed")
	}
}

// echoedToolCallIDs returns the tool_call_ids this request echoes back in
// role=tool messages — the linked-tier resolve key (the request is provably
// the next step of the flow whose response served those ids).
func echoedToolCallIDs(req *types.ChatRequest) []string {
	if req == nil {
		return nil
	}
	var ids []string
	for _, m := range req.Messages {
		if m.ToolCallID != "" {
			ids = append(ids, m.ToolCallID)
		}
	}
	return ids
}

// servedToolCallIDs returns the tool_call_ids our response minted — the
// linked-tier index key (a later request echoing them links to this step).
func servedToolCallIDs(resp *types.ChatResponse) []string {
	if resp == nil {
		return nil
	}
	var ids []string
	for _, ch := range resp.Choices {
		for _, tc := range ch.Message.ToolCalls {
			if tc.ID != "" {
				ids = append(ids, tc.ID)
			}
		}
	}
	return ids
}

// hashMessages returns a canonical SHA-256 over a message sequence, projecting
// each message to (role, content, tool_call_id). json.Marshal sorts map keys,
// so multimodal content (decoded as map[string]interface{}) hashes
// deterministically, and extra fields on a client-echoed assistant message
// (refusal, annotations, …) are ignored — so the hash of a state we serve
// matches the prefix the client re-sends verbatim on the next turn.
func hashMessages(msgs []types.Message) string {
	type nm struct {
		Role       string      `json:"r"`
		Content    interface{} `json:"c,omitempty"`
		ToolCallID string      `json:"t,omitempty"`
	}
	norm := make([]nm, 0, len(msgs))
	for _, m := range msgs {
		norm = append(norm, nm{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID})
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// conversationPrefixHash hashes the conversation state this request CONTINUES:
// all messages up to and including the last assistant message — the boundary
// of the prior served turn. Empty when there's no assistant message (a fresh
// thread: nothing to chain back to). Prefix-chaining resolve key (§A.2).
func conversationPrefixHash(req *types.ChatRequest) string {
	if req == nil {
		return ""
	}
	last := -1
	for i, m := range req.Messages {
		if m.Role == "assistant" {
			last = i
		}
	}
	if last < 0 {
		return ""
	}
	return hashMessages(req.Messages[:last+1])
}

// conversationStateHash hashes the conversation state serving this response
// LEAVES behind: the request's messages plus the assistant turn we returned.
// A later request whose prefix hash equals this is provably its next turn.
// Empty for a tool-call-only response (no assistant text) — the tool_call_id
// echo tier (§A.1) handles those. Prefix-chaining index key.
func conversationStateHash(req *types.ChatRequest, resp *types.ChatResponse) string {
	if req == nil || resp == nil {
		return ""
	}
	content := extractResponseContent(resp)
	if content == "" {
		return ""
	}
	msgs := make([]types.Message, 0, len(req.Messages)+1)
	msgs = append(msgs, req.Messages...)
	msgs = append(msgs, types.Message{Role: "assistant", Content: content})
	return hashMessages(msgs)
}

// cachePrefixHash hashes the span a vendor prompt-cache breakpoint would cover:
// the tools+system tier (docs/AIQG-PROMPT-CACHE-CONTROL.md §4.1). Anthropic
// renders tools → system → messages, so a breakpoint on the last system block
// caches tools and system together — this hashes exactly that span, and nothing
// after it. Empty when there is nothing cacheable to measure (no system text
// and no tools): a bare chat has no stable prefix, and hashing one anyway would
// collapse every ad-hoc call onto a single hash and report a phantom reuse rate.
//
// Measurement only (P0) — nothing here reaches the vendor.
//
// Included and why:
//   - model: vendor caches are model-scoped, so a switch is a full rebuild, not
//     a hit. Our own routing can switch models mid-conversation (§5.1), which is
//     precisely the effect this must not hide.
//   - tools: sorted by name, since array order is not semantic to the caller but
//     IS to the byte-level prefix match. Reordering alone would read as a miss.
//   - system: the concatenated role=system text, in order — order IS semantic
//     here (it is the rendered prefix).
//
// Excluded and why: sampling params, max_tokens, seed, stop, response_format.
// None of them render into the tools+system span, and per the vendor's
// invalidation hierarchy a tool_choice/thinking change preserves the tools and
// system tiers. Including them would split one cacheable prefix into many and
// under-report reuse — the opposite of agentFingerprint's goal, which is why
// this is a separate hash rather than a reuse of that one.
func cachePrefixHash(req *types.ChatRequest) string {
	if req == nil {
		return ""
	}

	var system strings.Builder
	for _, m := range req.Messages {
		if m.Role != "system" {
			continue
		}
		// Only text system content renders into the cacheable span; a
		// non-string body (multimodal) isn't a system prompt Anthropic accepts
		// (provider.go rejects it), so it cannot be part of this measurement.
		if s, ok := m.Content.(string); ok {
			system.WriteString(s)
			system.WriteString("\x00") // separator: keeps ["ab","c"] ≠ ["a","bc"]
		}
	}

	type toolSig struct {
		Name   string      `json:"n"`
		Desc   string      `json:"d,omitempty"`
		Params interface{} `json:"p,omitempty"`
	}
	var tools []toolSig
	for _, t := range req.Tools {
		tools = append(tools, toolSig{Name: t.Function.Name, Desc: t.Function.Description, Params: t.Function.Parameters})
	}
	for _, f := range req.Functions {
		tools = append(tools, toolSig{Name: f.Name, Desc: f.Description, Params: f.Parameters})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	if system.Len() == 0 && len(tools) == 0 {
		return ""
	}

	sig := struct {
		Model  string    `json:"m,omitempty"`
		System string    `json:"s,omitempty"`
		Tools  []toolSig `json:"t,omitempty"`
	}{Model: req.Model, System: system.String(), Tools: tools}

	b, err := json.Marshal(sig)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// agentFingerprint computes the request's structural signature for the
// fingerprinted tier (§B): the toolset (sorted tool/function names + their
// param schemas) plus the config shape (model, sampling params, stop,
// response_format). Programmatic agents pin these per code path and rarely
// randomize them, so the same signature recurring is strong evidence of the
// same agent type — even with zero identifying headers.
//
// Returns "" for a request with no fingerprintable structure (no tools /
// functions / response_format / stop): a bare chat (model + free-text
// messages) is too generic to attribute, and fingerprinting it would collapse
// every ad-hoc call into one phantom agent. max_tokens and seed are
// deliberately excluded — they're the config fields most likely to vary
// per-call, which would wrongly split one agent into many.
func agentFingerprint(req *types.ChatRequest) string {
	if req == nil {
		return ""
	}
	if len(req.Tools) == 0 && len(req.Functions) == 0 && req.ResponseFormat == nil && len(req.Stop) == 0 {
		return ""
	}
	type toolSig struct {
		Name   string      `json:"n"`
		Params interface{} `json:"p,omitempty"`
	}
	var tools []toolSig
	for _, t := range req.Tools {
		tools = append(tools, toolSig{Name: t.Function.Name, Params: t.Function.Parameters})
	}
	for _, f := range req.Functions {
		tools = append(tools, toolSig{Name: f.Name, Params: f.Parameters})
	}
	// Sort so tool-array reordering doesn't change the identity.
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	stop := append([]string(nil), req.Stop...)
	sort.Strings(stop)

	var rf interface{}
	if req.ResponseFormat != nil {
		rf = req.ResponseFormat
	}

	sig := struct {
		Tools          []toolSig   `json:"tools,omitempty"`
		Model          string      `json:"model,omitempty"`
		Temperature    *float32    `json:"temp,omitempty"`
		TopP           *float32    `json:"top_p,omitempty"`
		FreqPenalty    *float32    `json:"freq_pen,omitempty"`
		PresPenalty    *float32    `json:"pres_pen,omitempty"`
		Stop           []string    `json:"stop,omitempty"`
		ResponseFormat interface{} `json:"rf,omitempty"`
	}{
		Tools:          tools,
		Model:          req.Model,
		Temperature:    req.Temperature,
		TopP:           req.TopP,
		FreqPenalty:    req.FrequencyPenalty,
		PresPenalty:    req.PresencePenalty,
		Stop:           stop,
		ResponseFormat: rf,
	}
	b, err := json.Marshal(sig)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// applyExperimentOverride mutates the request per a running experiment's
// variant override (Phase D). Supports the model-swap (the canonical case —
// req.Model change reroutes via the model→provider mapping) and param-sweep
// axes. A vendor-only override (no model) is not applied here — that needs a
// forced-provider Route() arg; logged as a no-op by the caller if needed.
func applyExperimentOverride(req *types.ChatRequest, override json.RawMessage) {
	if len(override) == 0 {
		return
	}
	var o struct {
		Model  string `json:"model"`
		Params struct {
			Temperature *float32 `json:"temperature"`
			TopP        *float32 `json:"top_p"`
			MaxTokens   *int     `json:"max_tokens"`
		} `json:"params"`
	}
	if err := json.Unmarshal(override, &o); err != nil {
		return
	}
	if o.Model != "" {
		req.Model = o.Model
	}
	if o.Params.Temperature != nil {
		req.Temperature = o.Params.Temperature
	}
	if o.Params.TopP != nil {
		req.TopP = o.Params.TopP
	}
	if o.Params.MaxTokens != nil {
		req.MaxTokens = o.Params.MaxTokens
	}
}

// messageContentString flattens a Message.Content (string or
// []ContentPart for multimodal) into plain text for size/relevance
// measurement. Non-text parts (images) contribute nothing.
func messageContentString(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []types.ContentPart:
		var b strings.Builder
		for _, p := range v {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	case []interface{}:
		// JSON-decoded multimodal content arrives as []interface{} of maps.
		var b strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if t, _ := m["text"].(string); t != "" {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

// messagesByteLen is a coarse byte size of the full prompt, used only for
// the reduction MinTokens size gate.
func messagesByteLen(messages []types.Message) int {
	n := 0
	for _, m := range messages {
		n += len(messageContentString(m.Content))
	}
	return n
}

// lastUserText returns the text of the latest user-role message — the
// relevance anchor for shadow extraction.
func lastUserText(messages []types.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messageContentString(messages[i].Content)
		}
	}
	return ""
}

// sampleHit reports whether this request is in the shadow-measurement
// sample. A rate <= 0 means "measure all eligible traffic" (the natural
// default for a shadow policy with no explicit sample_rate); >= 1 also
// always hits.
func sampleHit(rate float64) bool {
	if rate <= 0 || rate >= 1 {
		return true
	}
	return rand.Float64() < rate
}

// parseOverrideReduction pulls a `reduction` block out of an experiment
// variant's override JSON and parses it as a ReductionPolicy. Returns nil
// when the override has no reduction config (the common model-swap case).
func parseOverrideReduction(override json.RawMessage) *policy.ReductionPolicy {
	if len(override) == 0 {
		return nil
	}
	var o struct {
		Reduction json.RawMessage `json:"reduction"`
	}
	if err := json.Unmarshal(override, &o); err != nil || len(o.Reduction) == 0 {
		return nil
	}
	rp, err := policy.ParseReduction(o.Reduction)
	if err != nil {
		return nil
	}
	return rp
}

// Retired (Phase 0, AIQG_CACHE_SAFE_REDUCTION.md §6): largestReducibleMessageIndex
// + applyReductionInline performed single-pass, in-place, per-turn reduction of
// the largest historical message. Editing already-cached content every turn with
// a query-dependent rule busted prompt caching (cheap 0.10× reads flipped back to
// full/creation rate). The gateway is now read-only (measures, never mutates);
// active application of reduction moves to the MCP proxy, at the source, once
// (§2/§9.A). gatekeeper.ReduceText remains for that at-source path.

// extractResponseContent extracts text content from a ChatResponse.
func extractResponseContent(resp *types.ChatResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	for _, choice := range resp.Choices {
		switch v := choice.Message.Content.(type) {
		case string:
			if v != "" {
				parts = append(parts, v)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// handleStreamingCompletion serves a streamed completion through the same
// execute path as the buffered handler. Failover happens only before the first
// byte reaches the client (see holdFirstChunk); once the SSE headers below are
// written the provider is committed and a later failure is relayed as the
// dialect's error event, never switched.
func (s *Server) handleStreamingCompletion(w http.ResponseWriter, r *http.Request, req *types.ChatRequest, initialProvider providers.LLMProvider, metadata *types.RouterMetadata) {
	chunks, err := execute(s, r, req, initialProvider, metadata, s.streamAttempts(s.canFailOver(r.Context(), req)))
	if err != nil {
		status, message := s.upstreamFailure(r, err, "Streaming failed")
		s.logger.WithError(err).
			WithField("provider", metadata.Provider).
			WithField("returned_status", status).
			Error("All streaming attempts failed")
		s.writeErrorCtx(w, r, status, message)
		return
	}

	// AIQG: stamp the routing-layer retry metadata (drives the MVP
	// Reliability score). For streaming the metadata is fixed at this
	// point — the retry chain ran fully before StreamCompletion was
	// invoked, so the AttemptCount + FallbackUsed are final.
	if metadata != nil {
		middleware.StampRetryMetadata(r.Context(), metadata.AttemptCount, metadata.FallbackUsed)
	}

	// Publish the routing decision as X-TAS-Router-* response headers instead
	// of a synthetic first SSE chunk (which broke strict OpenAI SDK stream
	// parsers). Must be set before WriteHeader.
	setRouterMetadataHeaders(w, metadata)

	// Set up SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	// Stream chunks through the wire-format encoder selected by the request
	// context (OpenAI `data:`/[DONE] SSE by default, native Anthropic
	// named-event SSE for /v1/messages). Token-usage + finish_reason stamping
	// stays here so both formats feed the AIQG event pipeline identically.
	// The buffer below keeps the tokens; only what goes to the caller is restored.
	enc := newRestoringEncoder(r.Context(), s.newStreamEncoder(w, r, req))
	buf := s.streamChunks(r.Context(), enc, chunks, metadata.Provider, metadata.Model)

	// AIQG LLM-as-judge (§6.6) on the STREAMING path — previously impossible,
	// because no response text survived the stream. Same sampling, exclusions
	// and attribution as the non-streaming call site.
	s.judge.maybeJudgeStream(r.Context(), w, req, buf)
	s.content.maybePublishStream(r.Context(), w, req, buf)
}

// calculateRetryDelay calculates delay for retry attempts
func (s *Server) calculateRetryDelay(config *types.RetryConfig, attempt int) time.Duration {
	var delay time.Duration

	switch config.BackoffType {
	case "exponential":
		multiplier := float64(uint(1) << uint(attempt)) // 2^attempt
		delay = time.Duration(float64(config.BaseDelay) * multiplier)
	case "linear":
		delay = time.Duration(int64(config.BaseDelay) * int64(attempt+1))
	default:
		// Default to exponential
		multiplier := float64(uint(1) << uint(attempt))
		delay = time.Duration(float64(config.BaseDelay) * multiplier)
	}

	// Cap at MaxDelay
	if config.MaxDelay > 0 && delay > config.MaxDelay {
		delay = config.MaxDelay
	}

	return delay
}

// isRetryableError checks if an error should be retried
func (s *Server) isRetryableError(err error, config *types.RetryConfig) bool {
	if len(config.RetryableErrors) == 0 {
		// Default retryable errors
		errStr := err.Error()
		return strings.Contains(errStr, "timeout") ||
			strings.Contains(errStr, "connection") ||
			strings.Contains(errStr, "unavailable") ||
			strings.Contains(errStr, "rate limit")
	}

	errStr := err.Error()
	for _, retryableError := range config.RetryableErrors {
		if strings.Contains(errStr, retryableError) {
			return true
		}
	}
	return false
}

// contains checks if slice contains value (utility function)
func contains(slice []string, value string) bool {
	for _, item := range slice {
		if item == value {
			return true
		}
	}
	return false
}

// handleListProviders lists all registered providers
func (s *Server) handleListProviders(w http.ResponseWriter, r *http.Request) {
	providers := s.router.ListProviders()

	response := map[string]interface{}{
		"providers": providers,
		"count":     len(providers),
		// Additive (Plan #23 R4): what each configured provider IS, keyed by
		// name, so the dashboard can list providers by display name, validate
		// a BYOK provider name, and probe a stored key against the right
		// endpoint. "providers" stays a bare name list for existing readers.
		"details": providerDetails(s.router, providers),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleListModels implements the OpenAI-compatible GET /v1/models endpoint so
// a stock OpenAI SDK's client.models.list() works against the gateway. It
// enumerates every model declared by every configured provider's capabilities,
// dedupes by id, and returns them in OpenAI's {object:"list", data:[…]} shape.
// Not wrapped in AIQG middleware — it's provider metadata, like /v1/providers.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	caps := s.router.GetCapabilities()

	// The Anthropic SDK's models.list() hits this same path but expects
	// Anthropic's native shape — serve it when the caller sends anthropic-version.
	if anthropicSDKRequest(r) {
		s.writeAnthropicModelList(w, caps)
		return
	}

	// Stable, deterministic output: sort providers, then models, dedupe by id.
	provNames := make([]string, 0, len(caps))
	for name := range caps {
		provNames = append(provNames, name)
	}
	sort.Strings(provNames)

	seen := make(map[string]struct{})
	list := types.OpenAIModelList{Object: "list", Data: []types.OpenAIModel{}}
	for _, pName := range provNames {
		pc := caps[pName]
		owner := pc.ProviderName
		if owner == "" {
			owner = pName
		}
		models := append([]types.ModelInfo(nil), pc.SupportedModels...)
		sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
		for _, m := range models {
			if m.Name == "" {
				continue
			}
			if _, dup := seen[m.Name]; dup {
				continue
			}
			seen[m.Name] = struct{}{}
			list.Data = append(list.Data, types.OpenAIModel{
				ID:      m.Name,
				Object:  "model",
				OwnedBy: owner,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

// handleGetModel implements the OpenAI-compatible GET /v1/models/{model}
// retrieve endpoint. Returns the first provider that declares the model, in
// OpenAI's model object shape; 404 when no provider offers it.
func (s *Server) handleGetModel(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["model"]
	caps := s.router.GetCapabilities()
	// Anthropic SDK's models.retrieve() expects Anthropic's model shape.
	if anthropicSDKRequest(r) {
		if s.writeAnthropicModel(w, caps, id) {
			return
		}
		s.writeErrorResponse(w, http.StatusNotFound, fmt.Sprintf("Model %s not found", id))
		return
	}
	for pName, pc := range caps {
		owner := pc.ProviderName
		if owner == "" {
			owner = pName
		}
		for _, m := range pc.SupportedModels {
			if m.Name == id {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(types.OpenAIModel{ID: m.Name, Object: "model", OwnedBy: owner})
				return
			}
		}
	}
	s.writeErrorResponse(w, http.StatusNotFound, fmt.Sprintf("Model %s not found", id))
}

// handleGetProvider gets information about a specific provider
func (s *Server) handleGetProvider(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	provider, exists := s.router.GetProvider(name)
	if !exists {
		s.writeErrorResponse(w, http.StatusNotFound, fmt.Sprintf("Provider %s not found", name))
		return
	}

	response := map[string]interface{}{
		"name":         name,
		"provider":     provider.GetProviderName(),
		"capabilities": provider.GetCapabilities(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleHealthCheck returns overall health status
func (s *Server) handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	health := s.router.GetHealthStatus()

	overallHealthy := true
	for _, status := range health {
		if status.Status != "healthy" {
			overallHealthy = false
			break
		}
	}

	response := map[string]interface{}{
		"status": func() string {
			if overallHealthy {
				return "healthy"
			} else {
				return "degraded"
			}
		}(),
		"providers": health,
		"timestamp": time.Now().Unix(),
	}

	statusCode := http.StatusOK
	if !overallHealthy {
		statusCode = http.StatusServiceUnavailable
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(response)
}

// handleProviderHealth returns health status for specific provider
func (s *Server) handleProviderHealth(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	health := s.router.GetHealthStatus()
	providerHealth, exists := health[name]
	if !exists {
		s.writeErrorResponse(w, http.StatusNotFound, fmt.Sprintf("Provider %s not found", name))
		return
	}

	response := map[string]interface{}{
		"provider":  name,
		"status":    providerHealth,
		"timestamp": time.Now().Unix(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleCapabilities returns capabilities of all providers
func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	capabilities := s.router.GetCapabilities()

	response := map[string]interface{}{
		"capabilities": capabilities,
		"timestamp":    time.Now().Unix(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleRoutingDecision returns routing decision without executing request
func (s *Server) handleRoutingDecision(w http.ResponseWriter, r *http.Request) {
	var req types.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("Invalid JSON: %v", err))
		return
	}

	// Generate request ID if not provided
	if req.ID == "" {
		req.ID = fmt.Sprintf("routing-%d", time.Now().UnixNano())
	}
	req.Timestamp = time.Now()

	// Get routing decision
	metadata, _, err := s.router.Route(r.Context(), &req)
	if err != nil {
		s.writeErrorResponse(w, routingFailureStatus(err), fmt.Sprintf("Routing failed: %v", err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(metadata)
}

// routingFailureStatus is the status for a request routing could not place.
// A model no provider serves is the caller's 404 (as GET /v1/models/{model}
// answers); a model whose providers are all unavailable, and every other
// routing failure, stays the 503 it has always been.
func routingFailureStatus(err error) int {
	var mn *routing.ModelNotServedError
	if errors.As(err, &mn) {
		return mn.HTTPStatus()
	}
	// A provider policy refusal is a decision, not an outage: retrying will
	// not change it, so it must not read as 503 (Plan #24 2c).
	if errors.Is(err, routing.ErrProviderNotAllowed) {
		return http.StatusForbidden
	}
	return http.StatusServiceUnavailable
}

// Helper functions

func (s *Server) writeErrorResponse(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	errorResp := map[string]interface{}{
		"error": map[string]interface{}{
			"message": message,
			"type":    "api_error",
			"code":    statusCode,
		},
		"timestamp": time.Now().Unix(),
	}

	json.NewEncoder(w).Encode(errorResp)
}

// responseWriter wraps http.ResponseWriter to capture status code
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher interface for streaming support
func (rw *responseWriter) Flush() {
	if flusher, ok := rw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// toMiddlewareExclusions converts routing's gate exclusions to the middleware
// sidecar's shape. Two conversions rather than a shared type, so neither the
// routing package nor the middleware depends on the event schema.
func toMiddlewareLevels(in []routing.GateLevel) []middleware.GateLevel {
	if len(in) == 0 {
		return nil
	}
	out := make([]middleware.GateLevel, len(in))
	for i, l := range in {
		out[i] = middleware.GateLevel{Model: l.Model, Level: l.Level, CellKey: l.CellKey, Samples: l.Samples,
			JudgedSamples: l.JudgedSamples, Efficacy: l.Efficacy, EfficacyJudged: l.EfficacyJudged, Fallback: l.Fallback}
	}
	return out
}

func toMiddlewareExclusions(in []routing.ExcludedCandidate) []middleware.GateExclusion {
	if len(in) == 0 {
		return nil
	}
	out := make([]middleware.GateExclusion, len(in))
	for i, e := range in {
		out[i] = middleware.GateExclusion{
			Provider: e.Provider, Model: e.Model,
			Dimension: e.Dimension, Reason: e.Reason,
		}
	}
	return out
}

// toScanFinding projects a Gatekeeper finding into the audit shape.
//
// The matched VALUE is deliberately not copied. Gatekeeper's own type carries
// the comment "never log actual PII" and supplies ValuePreview and ValueHash for
// exactly this purpose: an audit trail proving an SSN would have been redacted
// must not become the place that SSN is stored.
func toScanFinding(f scan.Finding, direction string) middleware.ScanFinding {
	frameworks := make([]string, 0, len(f.Frameworks))
	for _, fw := range f.Frameworks {
		frameworks = append(frameworks, string(fw.Framework))
	}
	return middleware.ScanFinding{
		PatternID:    f.PatternID,
		Severity:     string(f.Severity),
		Direction:    direction,
		FieldPath:    f.Location.FieldPath,
		Offset:       f.Location.Offset,
		Length:       f.Location.Length,
		ValuePreview: f.ValuePreview,
		ValueHash:    f.ValueHash,
		Confidence:   f.Confidence,
		Redacted:     f.Redacted,
		Frameworks:   frameworks,
	}
}
