package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/audit"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/local"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/proxy"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/version"
)

type configPaths struct {
	dir  string
	file string
}

// cliOptions holds the parsed command-line options.
type cliOptions struct {
	paths        configPaths
	verbose      bool
	validateOnly bool
	printSchema  bool
}

const (
	sdListenFdsStart = 3
)

func main() {
	if code, handled := runSubcommands(os.Args[1:]); handled {
		os.Exit(code)
	}

	opts, err := parseFlags()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		// Usage was written to stderr by parseArgs.
		os.Exit(2)
	}

	if opts.printSchema {
		schema, schemaErr := config.PrintSchema()
		if schemaErr != nil {
			fmt.Fprintf(os.Stderr, "error generating schema: %v\n", schemaErr)
			os.Exit(1)
		}
		fmt.Println(schema)
		return
	}

	cfg, secrets, err := loadConfig(opts.paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	logger := setupLoggerFromConfig(cfg, opts.verbose)
	logger.Info("starting nenya", "version", version.Version, "commit", version.Commit, "build_time", version.BuildTime)

	if opts.validateOnly {
		validateCtx, validateCancel := context.WithTimeout(context.Background(), 60*time.Second)
		if err := config.ValidateConfiguration(validateCtx, cfg, secrets, logger); err != nil {
			validateCancel()
			logger.Error("configuration validation failed", "err", err)
			os.Exit(1)
		}
		validateCancel()
		logger.Info("configuration validation passed")
		return
	}

	os.Exit(run(logger, cfg, secrets, opts.paths))
}

// errUsage marks a command-line usage error; main maps it to exit code 2
// (CONTRACT.md §3.4).
var errUsage = errors.New("usage error")

// runSubcommands dispatches the subcommands that run and exit without starting
// the server (CONTRACT.md §4): version, paths, example-config, service-unit,
// describe, and the config/secret single writers. It returns the process exit
// code and whether it handled the invocation.
func runSubcommands(args []string) (int, bool) {
	if handled, err := handleVersion(os.Stdout, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handlePaths(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleExampleConfig(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleServiceUnit(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleDescribe(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleConfig(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleSecret(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	if handled, err := handleAuditVerify(os.Stdout, os.Stderr, args); handled {
		return inspectionExitCode(err), true
	}
	return 0, false
}

// inspectionExitCode maps an inspection-command error to a process exit code
// following CONTRACT.md §3.4.
func inspectionExitCode(err error) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	default:
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
}

func parseFlags() (cliOptions, error) {
	return parseArgs(os.Stderr, os.Args[1:])
}

// versionJSON is the machine-readable version surface (CONTRACT.md §4.1).
type versionJSON struct {
	Version         string `json:"version"`
	Commit          string `json:"commit"`
	BuildTime       string `json:"build_time"`
	ContractVersion int    `json:"contract_version"`
}

// handleVersion implements the version surface: the `version` subcommand and
// the conventional `--version` flag. It runs before flag parsing so an
// explicit version request never falls through to server startup (unknown
// flags are otherwise ignored). It writes the result to w and reports whether
// it handled the invocation.
func handleVersion(w io.Writer, args []string) (bool, error) {
	jsonOut := false
	switch {
	case len(args) == 1 && (args[0] == "--version" || args[0] == "-version"):
	case len(args) > 0 && args[0] == "version":
		for _, arg := range args[1:] {
			if arg == "--json" {
				jsonOut = true
			}
		}
	default:
		return false, nil
	}

	if !jsonOut {
		_, err := fmt.Fprintln(w, version.Version)
		return true, err
	}

	encoded, err := json.Marshal(versionJSON{
		Version:         version.Version,
		Commit:          version.Commit,
		BuildTime:       version.BuildTime,
		ContractVersion: version.ContractVersion,
	})
	if err != nil {
		return true, fmt.Errorf("encode version: %w", err)
	}
	_, err = fmt.Fprintln(w, string(encoded))
	return true, err
}

// parseArgs parses command-line arguments. Unknown flags and malformed values
// are rejected: the error and usage are written to w and returned so the caller
// fails closed instead of starting the server against unintended defaults.
// flag.ErrHelp is returned after usage is printed.
func parseArgs(w io.Writer, args []string) (cliOptions, error) {
	fs := flag.NewFlagSet("nenya", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts cliOptions
	var configDir, configFile string

	fs.StringVar(&configDir, "config-dir", "", "Configuration directory (contains config.d/ or config.json)")
	fs.StringVar(&configFile, "config", "", "Single configuration file")
	fs.BoolVar(&opts.verbose, "verbose", false, "Enable debug-level request/response logging")
	fs.BoolVar(&opts.validateOnly, "validate", false, "Validate configuration and exit")
	fs.BoolVar(&opts.printSchema, "print-config-schema", false, "Print JSON Schema of config and exit")

	if err := fs.Parse(args); err != nil {
		fs.SetOutput(w)
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(w, "%v\n", err)
		}
		fs.Usage()
		return opts, err
	}

	opts.paths = effectiveConfigPaths(configDir, configFile)
	return opts, nil
}

func effectiveConfigPaths(configDir, configFile string) configPaths {
	dir, file := configDir, configFile

	if envConfigDir := os.Getenv("NENYA_CONFIG_DIR"); envConfigDir != "" {
		dir = envConfigDir
	}
	if envConfigFile := os.Getenv("NENYA_CONFIG_FILE"); envConfigFile != "" {
		file = envConfigFile
	}

	if dir == "" && file == "" {
		dir = "/etc/nenya/"
	}

	return configPaths{dir: dir, file: file}
}

func loadConfig(paths configPaths) (*config.Config, *config.SecretsConfig, error) {
	var cfg *config.Config
	var err error

	if paths.file != "" {
		cfg, err = config.Load(paths.file)
	} else {
		cfg, err = config.LoadFromDir(paths.dir)
	}
	if err != nil {
		return nil, nil, err
	}

	secrets, err := config.LoadSecretsBounded(secretsConfigRoot(paths), cfg.EffectiveSecretResolutionTimeout())
	if err != nil {
		return nil, nil, err
	}
	return cfg, secrets, nil
}

// secretsConfigRoot returns the config root whose secrets.json the loader also
// searches (CONTRACT.md §6.1 source 5): the directory in directory mode, empty
// in file mode, which loads exactly one file and no config.d.
func secretsConfigRoot(paths configPaths) string {
	if paths.file != "" {
		return ""
	}
	return paths.dir
}

func setupLoggerFromConfig(cfg *config.Config, verbose bool) *slog.Logger {
	if verbose {
		return infra.SetupLogger(true)
	}

	level, ok := config.ParseLogLevel(cfg.Server.LogLevel)
	if !ok && cfg.Server.LogLevel != "" {
		slog.Warn("invalid server.log_level, defaulting to info", "level", cfg.Server.LogLevel)
	}
	return infra.SetupLoggerWithLevel(level)
}

func applyListenAddrFromEnv(cfg *config.Config, logger *slog.Logger) bool {
	port := strings.TrimSpace(os.Getenv("PORT"))
	host := strings.TrimSpace(os.Getenv("HOST"))

	if port == "" && host == "" {
		return false
	}

	if port == "" {
		if host != "" {
			logger.Debug("HOST set but PORT unset, ignoring HOST", "HOST", host)
		}
		return false
	}

	p, err := net.LookupPort("tcp", port)
	if err != nil || p < 0 || p > 65535 {
		logger.Warn("invalid PORT value, ignoring", "PORT", port, "err", err)
		return false
	}

	addr := ":" + port
	if host != "" {
		addr = net.JoinHostPort(host, port)
	}
	cfg.Server.ListenAddr = addr
	return true
}

func run(logger *slog.Logger, cfg *config.Config, secrets *config.SecretsConfig, paths configPaths) int {
	// NENYA-137: the full validation suite only runs under -validate; the
	// network policy is cheap and ping-free, so it gates every start — an
	// invalid CA bundle or proxy URL must fail startup, not degrade egress.
	if policyErrs := config.ValidateNetworkPolicy(cfg); len(policyErrs) > 0 {
		for _, policyErr := range policyErrs {
			logger.Error("network policy invalid", "err", policyErr)
		}
		return 1
	}

	// NENYA-192: placeholder credentials carried by the config file refuse
	// startup the same way weak secrets documents do.
	if credErrs := config.ValidateConfigCredentialsStrength(cfg); len(credErrs) > 0 {
		for _, credErr := range credErrs {
			logger.Error("config credential refused", "err", credErr)
		}
		return 1
	}

	// NENYA-196: identity-referencing configuration (API-key agent scopes,
	// agent MCP server references, session-affinity ranges) must name sources
	// that exist before the gateway serves traffic — the same checks gate
	// -validate and the SIGHUP reload.
	if refErrs := config.ValidateConfigReferences(cfg, secrets, logger); len(refErrs) > 0 {
		for _, refErr := range refErrs {
			logger.Error("config reference invalid", "err", refErr)
		}
		return 1
	}

	startupCtx, startupCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer startupCancel()

	if prevAddr := cfg.Server.ListenAddr; applyListenAddrFromEnv(cfg, logger) && cfg.Server.ListenAddr != prevAddr {
		// HOST/PORT override server.listen_addr after config validation, so
		// the NENYA-131 telemetry-exposure warning must be re-evaluated
		// against the effective address. Skipped when the override matches
		// the config-file value (validation already covered it).
		config.WarnTelemetryExposure(cfg, logger)
	}

	gw := gateway.New(startupCtx, *cfg, secrets, logger)

	if cfg.LocalEngine != nil {
		engineManager := local.NewEngineManager(cfg.LocalEngine, cfg.Network, logger)
		gw.LocalEngineManager = engineManager
		gw.AgentState.LocalEngineCheck = engineManager
		logger.Info("local engine manager initialized",
			"base_url", cfg.LocalEngine.BaseURL,
			"auto_load", cfg.LocalEngine.AutoLoad)

		if err := engineManager.Startup(startupCtx); err != nil {
			logger.Warn("failed to load startup models", "err", err)
		}
	}

	// NENYA-362: the tamper-evident redaction audit log opens once, here,
	// and outlives every reload — the writer carries chain state and the
	// gateway field is carried across Reload. A failed open is fatal:
	// an operator who armed the audit log must not silently run without
	// it. Each Record is an unbuffered write(2); Close on the shutdown
	// paths is hygiene, not durability.
	auditWriter, auditSink, auditErr := startRedactionAudit(cfg, gw.Metrics, logger)
	if auditErr != nil {
		logger.Error("gateway startup aborted: redaction audit log", "err", auditErr)
		cleanupAbortedStartup(gw, logger)
		return 1
	}
	if auditSink != nil {
		gw.RedactionAudit = auditSink
	}

	chain, gates, err := buildInterceptorChain(gw, cfg, logger)
	if err != nil {
		logger.Error("gateway startup aborted: interceptor chain build failed", "err", err)
		_ = auditWriter.Close()
		cleanupAbortedStartup(gw, logger)
		return 1
	}
	gw.InterceptorChain = chain
	gw.MCPSecurityChain = chain.DeterministicSecuritySubset()
	gw.WindowFidelityGate = gates.windowFidelity
	gw.EgressScreenJudge = gates.egressScreen

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	p := &proxy.Proxy{ShutdownCtx: ctx}
	p.StoreGateway(gw)

	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)

	srv := buildServer(p, cfg.Server.ListenAddr)

	listener, addr, err := systemdListener(cfg.Server.ListenAddr)
	if err != nil {
		stop()
		logger.Error("failed to create listener", "err", err)
		return 1
	}

	defer stop()

	logger.Info("nenya ai gateway listening", "addr", addr, "socket_activation", listener != nil)
	logConfiguredAgents(logger, cfg)

	serverErr := make(chan error, 1)
	go serveHTTP(srv, listener, serverErr)

	return eventLoop(logger, paths, p, ctx, sighup, serverErr, srv)
}

// registerBouncer attaches the bouncer interceptor per its config:
// fail-closed mode keeps the interceptor registered even without engine
// targets (rejections are the point); fail-open mode without an engine
// is a no-op and skips registration.
func registerBouncer(chain *pipeline.InterceptorChain, gw *gateway.NenyaGateway, cfg *config.Config, logger *slog.Logger) {
	if cfg.Bouncer.Enabled != nil && !*cfg.Bouncer.Enabled {
		return
	}
	failOpen := cfg.Bouncer.EffectiveFailOpen()
	targets := len(cfg.Bouncer.Engine.ResolvedTargets)
	switch {
	case !failOpen && targets == 0:
		// No engine to call, so every oversized request fails
		// summarization and is rejected — exactly what fail-closed means.
		logger.Warn("bouncer fail_open=false with no engine configured: every oversized request with summarizable (string) content will be rejected with 403 error_kind=bouncer_error")
		chain.Register(proxy.NewBouncerInterceptor(gw, logger))
	case failOpen && targets == 0:
		logger.Warn("bouncer enabled but no engine resolved; interception is inactive")
	default:
		chain.Register(proxy.NewBouncerInterceptor(gw, logger))
	}
}

// judgmentGates bundles the advisory judgment gates built alongside the
// interceptor chain (AGENTS.md §11 grouping). All fields may be nil —
// a disabled site is a valid outcome, never an error.
type judgmentGates struct {
	windowFidelity *pipeline.Judge
	egressScreen   *pipeline.Judge
	tfidfRerank    *pipeline.Judge
}

// buildInterceptorChain assembles the interceptor chain in priority
// order plus the advisory judgment gates (window fidelity, egress
// screen, TF-IDF rerank). A compile failure in a security interceptor's
// patterns is fatal: the gateway must not start (or reload) without its
// full enforcement set. The gates may be nil (disabled) without error
// and are returned, not stored: callers assign them next to the chain.
func buildInterceptorChain(gw *gateway.NenyaGateway, cfg *config.Config, logger *slog.Logger) (*pipeline.InterceptorChain, judgmentGates, error) {
	gates := judgmentGates{
		windowFidelity: buildJudgmentGate(cfg, gw, logger, "summary_fidelity", pipeline.SummaryFidelityContract()),
		egressScreen:   buildJudgmentGate(cfg, gw, logger, pipeline.EgressScreenJudgmentName, pipeline.EgressScreenContract()),
	}
	chain := pipeline.NewInterceptorChain(logger)

	// Redact registration is gated on bouncer.enabled (pre-existing): with
	// the bouncer disabled, MCPSecurityChain (NENYA-136) carries no redact
	// stage and MCP tool-result rescans run entropy/injection only.
	if enabled := (cfg.Bouncer.Enabled != nil && *cfg.Bouncer.Enabled); enabled && len(gw.SecretPatterns) > 0 {
		redact := pipeline.NewRedactInterceptor(true, gw.SecretPatterns, cfg.Bouncer.RedactionLabel, gw.Metrics)
		// NENYA-362: arm the tamper-evident audit sink when the gateway
		// carries one (nil is the disabled default).
		redact.SetRedactionAudit(gw.RedactionAudit)
		chain.Register(redact)
	}

	if gw.EntropyFilter != nil {
		chain.Register(pipeline.NewEntropyInterceptor(gw.EntropyFilter, cfg.Bouncer.RedactionLabel, gw.Metrics))
	}

	// NENYA-357: reversible declared-term pseudonymization (priority 11 —
	// after redaction, before spotlighting) when the governance section is
	// enabled; the gateway carries the derived table/salt/restore map.
	// NENYA-360: a code-only operator enables the C050 stem cloak without
	// declared terms — the section gate is the salt requirement either way.
	if gw.PseudonymTable != nil || gw.StemCloaker != nil {
		pseudonymInterceptor := pipeline.NewPseudonymInterceptor(gw.PseudonymTable, gw.PseudonymSalt, gw.Metrics)
		pseudonymInterceptor.SetCodeCloaker(gw.StemCloaker)
		chain.Register(pseudonymInterceptor)
	}

	escalationDeps := &pipeline.InjectionEscalationDeps{
		ClientFor:    gw.ClientForModel,
		InjectAPIKey: gatewayAPIKeyInjector(gw),
		Logger:       logger,
		Metrics:      gw.Metrics,
	}
	injection, err := pipeline.NewInjectionInterceptor(cfg.Governance.Injection, cfg.Agents, gw.Metrics, escalationDeps)
	if err != nil {
		return nil, judgmentGates{}, fmt.Errorf("injection interceptor: %w", err)
	}
	// The gateway-marker matcher is derived from the LIVE canary
	// configuration so the NENYA-186 harness exemption always recognizes
	// exactly what InjectCanary renders for the same config — a SIGHUP
	// template change re-derives here (the chain is rebuilt on reload).
	markerRe, markerErr := pipeline.CanaryMarkerMatcher(cfg.Governance.Canary.EffectivePrefix(), cfg.Governance.Canary.EffectiveTemplate())
	if markerErr != nil {
		return nil, judgmentGates{}, fmt.Errorf("canary marker matcher: %w", markerErr)
	}
	injection.SetGatewayMarkerMatcher(markerRe)
	chain.Register(injection)

	if spotlight := pipeline.NewSpotlightInterceptor(cfg.Governance.Spotlight, cfg.Agents, gw.Metrics, logger); spotlight.RegistrationRequired() {
		spotlight.SetTierJudge(buildSpotlightTierGate(cfg, gw, logger))
		chain.Register(spotlight)
	}

	// 901e40cb: skill-shaped instruction blocks (repo/MCP skill surfaces)
	// envelop as untrusted data — the supply-chain hole upstream clients
	// never closed. Registered only when a surface could apply.
	if skills := pipeline.NewSkillInterceptor(cfg.Governance.Spotlight, cfg.Agents, gw.Metrics, logger); skills.RegistrationRequired() {
		chain.Register(skills)
	}

	gates.tfidfRerank = nil
	if cfg.Context.TFIDFQuerySource != "" {
		gates.tfidfRerank = buildTfidfRerankGate(cfg, gw, logger)
		chain.Register(pipeline.NewTFIDFInterceptor(pipeline.TFIDFInterceptorOpts{
			QuerySource:    cfg.Context.TFIDFQuerySource,
			ContextCfg:     cfg.Context,
			Logger:         logger,
			Rerank:         cfg.Governance.TfidfRerank,
			RerankJudge:    gates.tfidfRerank,
			Metrics:        gw.Metrics,
			SelectionCache: gw.TfidfSelections,
		}))
	}

	registerBouncer(chain, gw, cfg, logger)

	logger.Info("interceptor chain initialized", "count", len(chain.List()))
	return chain, gates, nil
}

// gatewayAPIKeyInjector returns the standard per-provider API key
// injection closure bound to the gateway (shared by every judgment-gate
// builder; AGENTS.md §11 — extracted at the 4th duplicate).
func gatewayAPIKeyInjector(gw *gateway.NenyaGateway) func(string, http.Header) error {
	return func(providerName string, headers http.Header) error {
		return routing.InjectAPIKeyWithGateway(providerName, gw, headers)
	}
}

// redactionAuditSink adapts the audit writer to the pipeline's
// structure-only sink interface (NENYA-362). Outcomes are counted:
// written on success, failed on any write error — the request that
// produced the redaction is never failed by the audit path, but a
// failure is loud (metric + warn) because it means the chain in the
// file will show a gap.
type redactionAuditSink struct {
	w       *audit.Writer
	metrics *infra.Metrics
	logger  *slog.Logger
}

// RecordRedactionEvent implements pipeline.RedactionAuditSink.
func (s *redactionAuditSink) RecordRedactionEvent(agent string, surface string, count int) {
	if err := s.w.Record(agent, surface, count); err != nil {
		s.metrics.RecordRedactionAudit("failed")
		s.logger.Warn("redaction audit write failed; chain will show a gap", "err", err)
		return
	}
	s.metrics.RecordRedactionAudit("written")
}

// startRedactionAudit opens the audit writer when the configuration
// arms it; (nil, nil, nil) when disabled. A failed open is the caller's
// fatal-startup signal.
func startRedactionAudit(cfg *config.Config, metrics *infra.Metrics, logger *slog.Logger) (*audit.Writer, *redactionAuditSink, error) {
	if !cfg.Governance.EffectiveRedactionAuditEnabled() {
		return nil, nil, nil
	}
	w, err := audit.Open(cfg.Governance.EffectiveRedactionAuditPath())
	if err != nil {
		return nil, nil, err
	}
	return w, &redactionAuditSink{w: w, metrics: metrics, logger: logger}, nil
}

// cleanupAbortedStartup releases what a partially-started gateway
// already acquired (engine preload pins, quota fetcher, MCP clients)
// before the process exits.
func cleanupAbortedStartup(gw *gateway.NenyaGateway, logger *slog.Logger) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if shutdownErr := gw.Shutdown(shutdownCtx); shutdownErr != nil {
		logger.Warn("cleanup after failed startup incomplete", "err", shutdownErr)
	}
}

// buildTfidfRerankGate constructs the TF-IDF rerank judge from the
// governance.tfidf_rerank section (the rerank tunes the deterministic
// pruning pass, so it is a sibling of the judgments map). Enabled
// toggles the site; budgets and engine come from the section with the
// standard engine inheritance applied at load. Any misconfiguration
// degrades to a logged nil — the rerank only rescues, never drops.
func buildTfidfRerankGate(cfg *config.Config, gw *gateway.NenyaGateway, logger *slog.Logger) *pipeline.Judge {
	r := cfg.Governance.TfidfRerank
	if r == nil || r.Enabled == nil || !*r.Enabled {
		return nil
	}
	if r.Engine == nil || len(r.Engine.ResolvedTargets) == 0 {
		logger.Warn("tfidf_rerank enabled but engine missing or unresolved; rerank disabled")
		return nil
	}
	judge, err := pipeline.NewJudge(
		pipeline.TfidfRerankContract().WithBudget(r.MaxBytes, r.TimeoutSeconds),
		r.Engine, pipeline.JudgeDeps{
			ClientFor:    gw.ClientForModel,
			InjectAPIKey: gatewayAPIKeyInjector(gw),
			Logger:       logger,
			Metrics:      gw.Metrics,
		})
	if err != nil {
		logger.Warn("tfidf_rerank disabled", "err", err)
		return nil
	}
	return judge
}

// buildJudgmentGate constructs the advisory judgment gate for one named
// governance.judgments entry: enabled toggles the site, and the entry's
// engine (with inheritance applied at load) adjudicates the code-owned
// contract under the entry's budgets. Any misconfiguration degrades to
// a logged nil — the gates only strengthen deterministic verdicts.
func buildJudgmentGate(cfg *config.Config, gw *gateway.NenyaGateway, logger *slog.Logger, name string, contract pipeline.JudgmentContract) *pipeline.Judge {
	jc := cfg.Governance.Judgments[name]
	if jc == nil || jc.Enabled == nil || !*jc.Enabled {
		return nil
	}
	if jc.Engine == nil || len(jc.Engine.ResolvedTargets) == 0 {
		logger.Warn("judgment gate enabled but engine missing or unresolved; gate disabled", "judgment", name)
		return nil
	}
	judge, err := pipeline.NewJudge(
		contract.WithBudget(jc.MaxBytes, jc.TimeoutSeconds).WithEscalateBelowConfidence(jc.EscalateBelowConfidence),
		jc.Engine, pipeline.JudgeDeps{
			ClientFor:    gw.ClientForModel,
			InjectAPIKey: gatewayAPIKeyInjector(gw),
			Logger:       logger,
			Metrics:      gw.Metrics,
		})
	if err != nil {
		logger.Warn("judgment gate disabled", "judgment", name, "err", err)
		return nil
	}
	return judge
}

// buildSpotlightTierGate constructs the spotlight-tier judge from the
// governance.spotlight.risk_tiers section (the tiering tunes the
// spotlight surface, so it lives beside it rather than in the judgments
// map). Enabled toggles the site; budgets and engine come from the
// section with the standard engine inheritance applied at load. Any
// misconfiguration degrades to a logged nil — ambiguous bands then fail
// closed to the high tier deterministically.
func buildSpotlightTierGate(cfg *config.Config, gw *gateway.NenyaGateway, logger *slog.Logger) *pipeline.Judge {
	rt := cfg.Governance.SpotlightRiskTiers()
	if rt == nil || rt.Enabled == nil || !*rt.Enabled {
		return nil
	}
	if rt.Engine == nil || len(rt.Engine.ResolvedTargets) == 0 {
		logger.Warn("spotlight risk_tiers enabled but engine missing or unresolved; ambiguous bands fail closed to high")
		return nil
	}
	judge, err := pipeline.NewJudge(
		pipeline.SpotlightTierContract().WithBudget(rt.MaxBytes, rt.TimeoutSeconds).WithEscalateBelowConfidence(rt.EscalateBelowConfidence),
		rt.Engine, pipeline.JudgeDeps{
			ClientFor:    gw.ClientForModel,
			InjectAPIKey: gatewayAPIKeyInjector(gw),
			Logger:       logger,
			Metrics:      gw.Metrics,
		})
	if err != nil {
		logger.Warn("spotlight risk_tiers judgment disabled", "err", err)
		return nil
	}
	return judge
}

func buildServer(p *proxy.Proxy, listenAddr string) *http.Server {
	return &http.Server{
		Addr:           listenAddr,
		Handler:        p,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   0,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 14,
	}
}

func logConfiguredAgents(logger *slog.Logger, cfg *config.Config) {
	if len(cfg.Agents) == 0 {
		return
	}
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	logger.Info("agents configured", "agents", names)
}

func serveHTTP(srv *http.Server, listener net.Listener, serverErr chan error) {
	if listener != nil {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	} else {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}
	close(serverErr)
}

func eventLoop(logger *slog.Logger, paths configPaths, p *proxy.Proxy, ctx context.Context, sighup chan os.Signal, serverErr chan error, srv *http.Server) int {
	for {
		select {
		case err := <-serverErr:
			logger.Error("server failed", "err", err)
			// Best-effort cleanup on the failure path too; the exit code
			// stays 1 regardless.
			_ = shutdownGateway(p, logger, 10*time.Second)
			return 1
		case <-sighup:
			logger.Info("SIGHUP received, reloading configuration...")
			reloadConfig(ctx, p, paths, logger)
		case <-ctx.Done():
			logger.Info("shutting down gracefully...")

			drainCtx, cancelDrain := context.WithTimeout(context.Background(), 30*time.Second)
			p.Shutdown.Store(true)
			srvErr := srv.Shutdown(drainCtx)
			cancelDrain()
			if srvErr != nil {
				logger.Error("HTTP server shutdown failed", "err", srvErr)
			}

			// MCP auto-saves get a short grace period beyond the drain so
			// a mid-CallTool save is not killed at exit.
			saveCtx, cancelSave := context.WithTimeout(context.Background(), 2*time.Second)
			p.WaitAutoSave(saveCtx)
			cancelSave()

			gwErr := shutdownGateway(p, logger, 15*time.Second)

			logger.Info("server stopped")
			// A timed-out drain means in-flight work was abandoned:
			// surface it in the exit code instead of exiting clean.
			if srvErr != nil || gwErr != nil {
				return 1
			}
			return 0
		}
	}
}

// shutdownGateway tears down gateway resources — quota fetcher, MCP
// transports, pinned local-engine models, secure memory — with its own
// time budget so HTTP drain time cannot starve resource cleanup.
func shutdownGateway(p *proxy.Proxy, logger *slog.Logger, budget time.Duration) error {
	gw := p.Gateway()
	if gw == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if err := gw.Shutdown(ctx); err != nil {
		logger.Error("gateway shutdown failed", "err", err)
		return err
	}
	// NENYA-362: close the audit writer after gateway teardown. Every
	// Record is an unbuffered write(2), so a close here is hygiene; the
	// type assertion keeps internal/audit out of the gateway's imports.
	if closer, ok := gw.RedactionAudit.(interface{ Close() error }); ok {
		if closeErr := closer.Close(); closeErr != nil {
			logger.Warn("redaction audit close incomplete", "err", closeErr)
		}
	}
	return nil
}

func reloadConfig(ctx context.Context, p *proxy.Proxy, paths configPaths, logger *slog.Logger) {
	logger.Info("reloading configuration", "config_dir", paths.dir, "config_file", paths.file)

	var newCfg *config.Config
	var err error

	if paths.file != "" {
		newCfg, err = config.Load(paths.file)
	} else {
		newCfg, err = config.LoadFromDir(paths.dir)
	}
	if err != nil {
		logger.Error("reload failed: could not load configuration", "err", err)
		return
	}

	newSecrets, err := config.LoadSecretsBounded(secretsConfigRoot(paths), newCfg.EffectiveSecretResolutionTimeout())
	if err != nil {
		logger.Error("reload failed: could not load secrets", "err", err)
		return
	}

	if err := config.ValidateConfigurationNoPing(ctx, newCfg, newSecrets, logger); err != nil {
		logger.Error("reload failed: configuration validation", "err", err)
		return
	}

	// NENYA-166: a previously-serving provider whose credential would be lost
	// (secret reference now failing, key removed from the secrets document)
	// rejects the reload atomically — the lenient swap-in semantics must never
	// silently drop serving capacity. The gateway is not touched on this path.
	stillConfigured := make(map[string]struct{}, len(newCfg.Providers))
	for name := range newCfg.Providers {
		stillConfigured[name] = struct{}{}
	}
	if lost := config.ServeContinuityIssues(p.Gateway().Providers, config.ResolveProviders(newCfg, newSecrets), stillConfigured); len(lost) > 0 {
		if g := p.Gateway(); g != nil {
			g.Metrics.RecordReloadRejected("provider_continuity")
		}
		logger.Error("reload rejected: providers serving before the reload would lose their credential",
			"providers", lost)
		return
	}

	// 8c5722d1 item 5 (round-1 MINOR-1 corrected): a policy-identical reload
	// skips the interceptor-chain build and gateway swap. Validation and the
	// NENYA-166 continuity check still gate the skip — they run ABOVE, so a
	// policy-identical document that would fail validation is rejected
	// before the skip can fire. The hash covers the resolved credentials, so
	// a rotated key still reloads; a hash of 0 (marshal failure) disables
	// the skip.
	if old := p.Gateway(); old != nil && old.PolicyHash != 0 {
		if h := config.EffectivePolicyHash(newCfg, newSecrets); h == old.PolicyHash {
			old.Metrics.RecordReloadSkipped("unchanged")
			logger.Info("reload skipped: effective policy unchanged", "policy_hash", h)
			return
		}
	}

	// Reload builds the new gateway without touching the serving one
	// (AUD-07): the swap below is the first irreversible step, so the new
	// configuration is proven complete — interceptor chain included —
	// before it can become the serving gateway, and an abort path never
	// has to unwind a closed gateway. Disposal of the old gateway is the
	// caller's job, after the swap.
	if err := pipeline.ValidateInjectionPatterns(newCfg.Governance.Injection); err != nil {
		logger.Error("configuration reload aborted: injection pattern validation failed", "err", err)
		return
	}

	oldGW := p.Gateway()
	newGW := oldGW.Reload(ctx, *newCfg, newSecrets)
	newChain, gates, chainErr := buildInterceptorChain(newGW, newCfg, logger)
	if chainErr != nil {
		// Fatal path (no drain): the process terminates immediately and the
		// supervisor restarts it, so in-flight requests die with the process
		// either way. Dispose of the old gateway's resources on the way out
		// (AUD-07 moved the close out of Reload — this path owns it now).
		oldGW.Close()
		logger.Error("configuration reload aborted: interceptor chain build failed; terminating", "err", chainErr)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := newGW.Shutdown(shutdownCtx); shutdownErr != nil {
			logger.Warn("orphaned gateway cleanup incomplete", "err", shutdownErr)
		}
		os.Exit(1)
	}
	newGW.InterceptorChain = newChain
	newGW.MCPSecurityChain = newChain.DeterministicSecuritySubset()
	newGW.WindowFidelityGate = gates.windowFidelity
	newGW.EgressScreenJudge = gates.egressScreen
	p.StoreGateway(newGW)

	// AUD-07 (NENYA-215): the swap is complete — new requests land on the
	// new gateway from here on. The OLD gateway's resources (SecureMem with
	// the provider keys, MCP clients, response cache, quota fetcher) close
	// only after its in-flight requests drain, bounded by the configured
	// drain timeout. The wait must not block the swap path (a SIGHUP during
	// a long drain would otherwise be dropped), so it runs detached; its
	// lifecycle is bounded by the drain context's deadline.
	drainCtx, cancel := context.WithTimeout(context.Background(), newCfg.EffectiveReloadDrainTimeout())
	go func() {
		defer cancel()
		// Fire-and-forget MCP auto-save goroutines run OUTSIDE the request
		// admission gate (they outlive the request that spawned them) and
		// may still resolve the old gateway: wait for them (bounded, the
		// same grace process shutdown grants) before the drain closes the
		// MCP clients under a mid-CallTool save (AUD-07 review).
		p.WaitAutoSave(drainCtx)
		oldGW.CloseWhenDrained(drainCtx)
	}()

	logger.Info("configuration reloaded successfully")
}

func systemdListener(defaultAddr string) (net.Listener, string, error) {
	listenPid := os.Getenv("LISTEN_PID")
	if listenPid == "" {
		return nil, defaultAddr, nil
	}

	pid, err := strconv.Atoi(listenPid)
	if err != nil {
		return nil, defaultAddr, nil
	}

	if pid != os.Getpid() {
		return nil, defaultAddr, nil
	}

	listenFds := os.Getenv("LISTEN_FDS")
	if listenFds == "" {
		return nil, defaultAddr, nil
	}

	nfds, err := strconv.Atoi(listenFds)
	if err != nil || nfds == 0 {
		return nil, defaultAddr, nil
	}

	fd := os.NewFile(uintptr(sdListenFdsStart), "systemd")
	listener, err := net.FileListener(fd)
	_ = fd.Close()
	if err != nil {
		return nil, defaultAddr, err
	}

	_ = os.Unsetenv("LISTEN_PID")
	_ = os.Unsetenv("LISTEN_FDS")
	_ = os.Unsetenv("LISTEN_FDNAMES")

	addr := listener.Addr().String()
	return listener, addr, nil
}
