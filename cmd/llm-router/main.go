package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/redis/go-redis/v9"

	"github.com/tributary-ai/llm-router-waf/internal/config"
	"github.com/tributary-ai/llm-router-waf/internal/gatekeeper"
	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/providers/anthropic"
	"github.com/tributary-ai/llm-router-waf/internal/providers/openai"
	"github.com/tributary-ai/llm-router-waf/internal/registry"
	"github.com/tributary-ai/llm-router-waf/internal/registry/adapters"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/server"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// Application represents the main application
type Application struct {
	config  *config.Config
	router  *routing.Router
	server  *server.Server
	logger  *logrus.Logger
	regSync *registry.SyncEngine // nil unless the model registry is enabled
}

// The concrete providers must satisfy the registry discovery interfaces so
// setupRegistry can build adapters from them. Enforced at compile time.
var (
	_ adapters.OpenAIModelLister    = (*openai.OpenAIProvider)(nil)
	_ adapters.AnthropicModelProber = (*anthropic.AnthropicProvider)(nil)
	_ routing.ModelRegistry         = (*registry.Registry)(nil)
)

// NewApplication creates a new application instance
func NewApplication(configPath string) (*Application, error) {
	// Load configuration
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Setup logger
	logger := logrus.New()
	if err := setupLogger(logger, cfg.Logging); err != nil {
		return nil, fmt.Errorf("failed to setup logger: %w", err)
	}

	// Create router
	routerInstance := routing.NewRouter(logger)

	// Register providers
	if err := registerProviders(routerInstance, cfg, logger); err != nil {
		return nil, fmt.Errorf("failed to register providers: %w", err)
	}

	// Start background provider health checks so each replica probes providers at
	// boot and every interval, independent of request traffic. Without this, idle
	// replicas report providers as "unknown" -> /health returns 503.
	routerInstance.SetHealthCheckInterval(cfg.Router.HealthCheckInterval)
	routerInstance.StartHealthChecks(context.Background())

	// Create server
	serverInstance, err := server.NewServer(routerInstance, cfg.ToServerConfig(), logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create server: %w", err)
	}

	// Initialize Gatekeeper content scanning
	if cfg.Gatekeeper.Enabled {
		gkCfg := gatekeeper.Config{
			Enabled:           cfg.Gatekeeper.Enabled,
			FailOpen:          cfg.Gatekeeper.FailOpen,
			HonorAttestations: cfg.Gatekeeper.HonorAttestations,
			ScanTimeout:       cfg.Gatekeeper.ScanTimeout,
			Inbound: gatekeeper.ScanDirectionConfig{
				Enabled:         cfg.Gatekeeper.Inbound.Enabled,
				ScanProfile:     cfg.Gatekeeper.Inbound.ScanProfile,
				TrustTier:       cfg.Gatekeeper.Inbound.TrustTier,
				BlockOnCritical: cfg.Gatekeeper.Inbound.BlockOnCritical,
				ScanPolicy: gatekeeper.ScanPolicy{
					AlwaysScanRoles: cfg.Gatekeeper.Inbound.ScanPolicy.AlwaysScanRoles,
					NeverScanRoles:  cfg.Gatekeeper.Inbound.ScanPolicy.NeverScanRoles,
					TrustMetaKey:    "trust",
					PreScannedValue: "pre_scanned",
				},
			},
			Outbound: gatekeeper.ScanDirectionConfig{
				Enabled:         cfg.Gatekeeper.Outbound.Enabled,
				ScanProfile:     cfg.Gatekeeper.Outbound.ScanProfile,
				TrustTier:       cfg.Gatekeeper.Outbound.TrustTier,
				BlockOnCritical: cfg.Gatekeeper.Outbound.BlockOnCritical,
				ScanPolicy: gatekeeper.ScanPolicy{
					AlwaysScanRoles: cfg.Gatekeeper.Outbound.ScanPolicy.AlwaysScanRoles,
					NeverScanRoles:  cfg.Gatekeeper.Outbound.ScanPolicy.NeverScanRoles,
					TrustMetaKey:    "trust",
					PreScannedValue: "pre_scanned",
				},
			},
			Extraction: gatekeeper.ExtractionConfig{
				Enabled:        cfg.Gatekeeper.Extraction.Enabled,
				OllamaURL:      cfg.Gatekeeper.Extraction.OllamaURL,
				EmbedModel:     cfg.Gatekeeper.Extraction.EmbedModel,
				MinContentSize: cfg.Gatekeeper.Extraction.MinContentSize,
				ApplyDisabled:  cfg.Gatekeeper.Extraction.ApplyDisabled,
				SLMEnabled:     cfg.Gatekeeper.Extraction.SLMEnabled,
				SLMProvider:    cfg.Gatekeeper.Extraction.SLMProvider,
				SLMModel:       cfg.Gatekeeper.Extraction.SLMModel,
				SLMBaseURL:     cfg.Gatekeeper.Extraction.SLMBaseURL,
				SLMAPIKey:      cfg.Gatekeeper.Extraction.SLMAPIKey,
				SLMMaxTokens:   cfg.Gatekeeper.Extraction.SLMMaxTokens,
			},
			Redaction: gatekeeper.RedactionConfig{
				Enabled:  cfg.Gatekeeper.Redaction.Enabled,
				Strategy: cfg.Gatekeeper.Redaction.Strategy,
			},
		}

		gkClient, err := gatekeeper.New(gkCfg, logger)
		if err != nil {
			logger.WithError(err).Warn("Failed to initialize Gatekeeper, content scanning disabled")
		} else {
			bypassMgr := gatekeeper.NewBypassManager(
				gatekeeper.NewInMemoryBypassStore(),
				&gatekeeper.NoopAuditLogger{},
				logger,
			)
			if so := cfg.Gatekeeper.ScanOnce; so.Enabled {
				if so.RedisURL == "" {
					logger.Warn("Gatekeeper scan-once enabled but no Redis URL; scanning every turn")
				} else if store, err := gatekeeper.NewRedisScanOnceStore(so.RedisURL); err != nil {
					logger.WithError(err).Warn("Gatekeeper scan-once store init failed; scanning every turn")
				} else {
					gkClient.SetScanOnceStore(store, gatekeeper.ScanOnceConfig{
						Enabled: true, TTL: so.TTL, Timeout: so.Timeout,
						BuildID: events.GatewayVersion,
					})
					logger.Info("Gatekeeper scan-once enabled (findings counted once per conversation)")
				}
			}
			serverInstance.SetGatekeeper(gkClient, &gkCfg, bypassMgr)
			logger.Info("Gatekeeper content scanning enabled")
		}
	}

	// Model registry (epic #2). Constructed only when enabled; the engine is
	// started in Run so it shares the app's shutdown context. Nothing consults
	// the registry yet — routing integration is the next slice (#5).
	regSync := setupRegistry(routerInstance, serverInstance, cfg, logger)

	return &Application{
		config:  cfg,
		router:  routerInstance,
		server:  serverInstance,
		logger:  logger,
		regSync: regSync,
	}, nil
}

// setupRegistry builds the model registry and its sync engine from the
// registered providers, or returns nil when the registry is disabled (the
// default). It wires discovery adapters from the concrete providers, loads any
// persisted snapshot, and returns the engine for Run to start.
func setupRegistry(router *routing.Router, srv *server.Server, cfg *config.Config, logger *logrus.Logger) *registry.SyncEngine {
	rc := cfg.Registry
	if !rc.Enabled {
		return nil
	}

	var store registry.Store
	if rc.RedisURL != "" {
		if opt, err := redis.ParseURL(rc.RedisURL); err != nil {
			logger.WithError(err).Warn("registry: invalid redis_url; using in-memory store")
			store = registry.NewMemoryStore()
		} else {
			store = registry.NewRedisStore(redis.NewClient(opt), rc.ValidationTTL)
		}
	} else {
		store = registry.NewMemoryStore()
	}
	reg := registry.New(store, logger)

	// Build discovery adapters from the concrete providers (which satisfy the
	// adapter interfaces — enforced at compile time above). One per configured
	// provider, keyed by NAME and chosen by KIND: an OpenAI-kind vendor is
	// discovered through its own GET /models, an Anthropic-kind one by probing
	// its configured models (Plan #23 R3).
	resolved, _ := cfg.ResolvedProviders() // validated at load
	for _, rp := range resolved {
		p, ok := router.GetProvider(rp.Name)
		if !ok {
			continue
		}
		switch rp.Kind {
		case providers.KindOpenAI:
			if lister, ok := p.(adapters.OpenAIModelLister); ok {
				a := adapters.NewOpenAIAdapter(lister, rp.Models, logger).
					WithName(rp.Name, providers.IsFirstPartyEndpoint(rp.Kind, rp.BaseURL))
				reg.RegisterAdapter(rp.Name, a)
			}
		case providers.KindAnthropic:
			if prober, ok := p.(adapters.AnthropicModelProber); ok {
				reg.RegisterAdapter(rp.Name, adapters.NewAnthropicAdapter(prober, rp.Models, logger).WithName(rp.Name))
			}
		}
	}

	if err := reg.Load(context.Background()); err != nil {
		logger.WithError(err).Warn("registry: initial load failed; starting empty")
	}

	// Let the router consult the registry (alias resolution + fallback off
	// deprecated/unavailable models) during routing, and the server serve the
	// admin endpoints.
	router.SetRegistry(reg)

	engine := registry.NewSyncEngine(reg, registry.SyncConfig{
		Enabled:        true,
		SyncInterval:   rc.SyncInterval,
		ValidationTTL:  rc.ValidationTTL,
		StartupSync:    rc.StartupSync,
		RetryOnFailure: rc.RetryOnFailure,
		Fallback:       registry.FallbackConfig{Enabled: rc.Fallback.Enabled, Strategy: rc.Fallback.Strategy},
		Aliases:        rc.Aliases,
	}, logger)
	srv.SetRegistry(reg, engine)

	// Expose llm_router_model_status from the registry at scrape time. A
	// duplicate registration (a second app in the same process, as tests do) is
	// not fatal.
	if err := routermetrics.RegisterModelStatus(srv.ModelStatusSamples); err != nil {
		logger.WithError(err).Debug("registry: model-status collector already registered")
	}

	logger.WithFields(logrus.Fields{
		"redis_backed":  rc.RedisURL != "",
		"sync_interval": rc.SyncInterval,
		"startup_sync":  rc.StartupSync,
	}).Info("Model registry enabled")

	return engine
}

// staticModels returns a provider's configured models (pricing/capabilities) to
// enrich discovery, or nil when no provider of that name is configured.
func staticModels(cfg *config.Config, provider string) []types.ModelInfo {
	resolved, err := cfg.ResolvedProviders()
	if err != nil {
		return nil
	}
	for _, rp := range resolved {
		if rp.Name == provider {
			return rp.Models
		}
	}
	return nil
}

// Run starts the application
func (app *Application) Run() error {
	app.logger.Info("Starting LLM Router WAF")

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the model-registry sync engine (if enabled). It shares this ctx, so
	// the shutdown cancel stops it gracefully.
	if app.regSync != nil {
		go app.regSync.Run(ctx)
	}

	// Setup signal handling for graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start server in a goroutine
	serverErrors := make(chan error, 1)
	go func() {
		app.logger.WithField("address", ":"+app.config.Server.Port).Info("HTTP server starting")
		if err := app.server.Start(); err != nil {
			serverErrors <- fmt.Errorf("server failed to start: %w", err)
		}
	}()

	// Wait for shutdown signal or server error
	select {
	case err := <-serverErrors:
		return fmt.Errorf("server error: %w", err)
	case sig := <-sigChan:
		app.logger.WithField("signal", sig.String()).Info("Shutdown signal received")
	}

	// Graceful shutdown
	app.logger.Info("Starting graceful shutdown...")

	// Create shutdown context with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(ctx, 30*time.Second)
	defer shutdownCancel()

	// Shutdown server
	if err := app.server.Stop(shutdownCtx); err != nil {
		app.logger.WithError(err).Error("Server shutdown error")
		return fmt.Errorf("server shutdown failed: %w", err)
	}

	app.logger.Info("Graceful shutdown completed")
	return nil
}

// setupLogger configures the logger based on configuration
func setupLogger(logger *logrus.Logger, config config.LoggingConfig) error {
	// Set log level
	level, err := logrus.ParseLevel(config.Level)
	if err != nil {
		return fmt.Errorf("invalid log level %s: %w", config.Level, err)
	}
	logger.SetLevel(level)

	// Set log format
	switch config.Format {
	case "json":
		logger.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: time.RFC3339,
		})
	case "text":
		logger.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: time.RFC3339,
		})
	default:
		return fmt.Errorf("invalid log format: %s", config.Format)
	}

	// Set output
	switch config.Output {
	case "stdout":
		logger.SetOutput(os.Stdout)
	case "stderr":
		logger.SetOutput(os.Stderr)
	default:
		// Assume it's a file path
		file, err := os.OpenFile(config.Output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			return fmt.Errorf("failed to open log file %s: %w", config.Output, err)
		}
		logger.SetOutput(file)
	}

	return nil
}

// registerProviders registers one provider per configured entry, under the
// entry's NAME (its identity for metrics, billing, events and BYOK), building
// the client its KIND names. The legacy providers.openai / providers.anthropic
// keys arrive here as entries named "openai" and "anthropic", in that order,
// exactly as they were registered before named providers existed.
func registerProviders(router *routing.Router, cfg *config.Config, logger *logrus.Logger) error {
	resolved, err := cfg.ResolvedProviders()
	if err != nil {
		return err
	}
	providersRegistered := 0
	for _, rp := range resolved {
		if rp.APIKey == "" {
			continue
		}
		p, err := buildProvider(rp, logger)
		if err != nil {
			return err
		}
		router.RegisterProvider(rp.Name, p)
		router.SetHosting(rp.Name, rp.Hosting)
		// Declared prices become the cost table's rates for this name, so
		// every accounting path (events, metrics, judge spend) prices the
		// vendor without code. Legacy entries keep the in-binary table.
		for model, rate := range rp.Priced {
			clear.RegisterPricing(rp.Name, model, rate[0], rate[1])
		}
		routermetrics.SeedProvider(rp.Name)

		unpriced := 0
		for _, m := range rp.Models {
			if m.Unpriced {
				unpriced++
			}
		}
		logger.WithFields(logrus.Fields{
			"provider":        rp.Name,
			"kind":            rp.Kind,
			"base_url":        rp.BaseURL,
			"models":          len(rp.Models),
			"unpriced_models": unpriced,
			"features":        rp.Features,
			"jurisdiction":    rp.Hosting.Jurisdiction,
			"region":          rp.Hosting.Region,
		}).Info("Provider registered")
		providersRegistered++
	}

	if providersRegistered == 0 {
		return fmt.Errorf("no providers were registered - check your configuration and API keys")
	}

	logger.WithField("count", providersRegistered).Info("Provider registration completed")
	return nil
}

// buildProvider constructs the client a resolved entry's kind names.
func buildProvider(rp config.ResolvedProvider, logger *logrus.Logger) (providers.LLMProvider, error) {
	features := rp.Features
	switch rp.Kind {
	case providers.KindOpenAI:
		return openai.NewOpenAIProvider(&openai.OpenAIConfig{
			APIKey: rp.APIKey, BaseURL: rp.BaseURL, OrgID: rp.OrgID,
			Models: rp.Models, Timeout: rp.Timeout,
			Name: rp.Name, DisplayName: rp.DisplayName, Features: &features,
			Configured: !rp.Legacy,
		}, logger), nil
	case providers.KindAnthropic:
		return anthropic.NewAnthropicProvider(&anthropic.AnthropicConfig{
			APIKey: rp.APIKey, BaseURL: rp.BaseURL,
			Models: rp.Models, Timeout: rp.Timeout,
			Name: rp.Name, DisplayName: rp.DisplayName, Features: &features,
			Configured: !rp.Legacy,
		}, logger), nil
	}
	return nil, fmt.Errorf("provider %q: unknown kind %q", rp.Name, rp.Kind)
}

// printUsage prints application usage information
func printUsage() {
	fmt.Fprintf(os.Stderr, "Usage: %s [options]\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "\nOptions:\n")
	flag.PrintDefaults()
	fmt.Fprintf(os.Stderr, "\nEnvironment Variables:\n")
	fmt.Fprintf(os.Stderr, "  OPENAI_API_KEY         OpenAI API key\n")
	fmt.Fprintf(os.Stderr, "  ANTHROPIC_API_KEY      Anthropic API key\n")
	fmt.Fprintf(os.Stderr, "  LLM_ROUTER_PORT        Server port (default: 8080)\n")
	fmt.Fprintf(os.Stderr, "  LLM_ROUTER_LOG_LEVEL   Log level (debug,info,warn,error,fatal)\n")
	fmt.Fprintf(os.Stderr, "  LLM_ROUTER_LOG_FORMAT  Log format (json,text)\n")
	fmt.Fprintf(os.Stderr, "  LLM_ROUTER_DEFAULT_STRATEGY  Default routing strategy\n")
	fmt.Fprintf(os.Stderr, "  PROVIDERS_FILE         YAML file of extra named providers (list: [...]), read at startup\n")
	fmt.Fprintf(os.Stderr, "\nExamples:\n")
	fmt.Fprintf(os.Stderr, "  %s --config configs/config.yaml\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "  OPENAI_API_KEY=sk-xxx ANTHROPIC_API_KEY=sk-ant-xxx %s\n", os.Args[0])
}

func main() {
	// Parse command line flags
	var (
		configPath = flag.String("config", "", "Path to configuration file")
		showHelp   = flag.Bool("help", false, "Show help message")
		version    = flag.Bool("version", false, "Show version information")
	)
	flag.Parse()

	// Show help if requested
	if *showHelp {
		printUsage()
		os.Exit(0)
	}

	// Show version if requested
	if *version {
		fmt.Printf("LLM Router WAF v1.0.0\n")
		fmt.Printf("Build Date: %s\n", time.Now().Format("2006-01-02"))
		os.Exit(0)
	}

	// Create and run application
	app, err := NewApplication(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create application: %v\n", err)
		os.Exit(1)
	}

	// Run application
	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Application error: %v\n", err)
		os.Exit(1)
	}
}
