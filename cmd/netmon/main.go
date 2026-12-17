package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/vponomarev/network-monitor/internal/bandwidth"
	"github.com/vponomarev/network-monitor/internal/buildinfo"
	"github.com/vponomarev/network-monitor/internal/collector"
	"github.com/vponomarev/network-monitor/internal/config"
	"github.com/vponomarev/network-monitor/internal/conntrack"
	"github.com/vponomarev/network-monitor/internal/discovery"
	"github.com/vponomarev/network-monitor/internal/dns"
	"github.com/vponomarev/network-monitor/internal/health"
	"github.com/vponomarev/network-monitor/internal/irqaffinity"
	"github.com/vponomarev/network-monitor/internal/latency"
	"github.com/vponomarev/network-monitor/internal/losscollector"
	"github.com/vponomarev/network-monitor/internal/metadata"
	"github.com/vponomarev/network-monitor/internal/metrics"
	"github.com/vponomarev/network-monitor/internal/reload"
	"github.com/vponomarev/network-monitor/internal/topology"
	"go.uber.org/zap"
)

var (
	Version   = "dev"
	BuildTime = "unknown"
	GitCommit = "unknown"
)

func displayConfigPath(path string) string {
	if path == "" {
		return "<built-in defaults>"
	}
	return path
}

func requireAuthMiddleware(handler http.Handler, authToken string) http.Handler {
	if authToken == "" {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(token), []byte("Bearer "+authToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func main() {
	buildInfo := buildinfo.New("netmon", Version, GitCommit, BuildTime)

	// Parse command line flags
	enableTracing := flag.Bool("enable-tracing", false, "Automatically enable TCP retransmit tracing (requires root)")
	configPath := flag.String("config", "", "Path to configuration file (overrides NETMON_CONFIG env var)")
	showVersion := flag.Bool("version", false, "Print version and build information")
	flag.Parse()
	if *showVersion {
		if err := buildInfo.WriteText(os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to print version: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Load configuration
	if *configPath == "" {
		*configPath = os.Getenv("NETMON_CONFIG")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	// Enable tracing if requested
	if *enableTracing {
		logger, _ := zap.NewDevelopment() // Temporary logger for early messages
		logger.Info("Enabling TCP retransmit tracing",
			zap.String("path", collector.GetTracepointEnablePath()))
		if err := collector.EnableTracepoint(collector.GetTracepointEnablePath()); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to enable tracing: %v\n", err)
			os.Exit(1)
		}
		logger.Info("TCP retransmit tracing enabled successfully")
	}

	// Initialize logger
	logger, err := initLogger(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()

	// Check if tracing is enabled (warn if not) — only relevant for the legacy
	// trace_pipe loss source; the eBPF source does not use the text tracepoint.
	if cfg.Global.LossSource == "tracepipe" {
		collector.CheckAndWarnTracepoint(logger, collector.GetTracepointEnablePath())
	}

	logger.Info("Starting Network Monitor",
		zap.String("version", Version),
		zap.String("config", displayConfigPath(*configPath)),
	)

	// Initialize metadata matchers (from local files - required for startup)
	locationMatcher, err := metadata.NewLocationMatcher(cfg.Metadata.Locations.Path, logger)
	if err != nil {
		logger.Warn("Failed to load locations, using empty matcher", zap.Error(err))
		locationMatcher = metadata.NewEmptyLocationMatcher(logger)
	} else {
		logger.Info("Locations loaded",
			zap.String("path", cfg.Metadata.Locations.Path),
			zap.Int("count", locationMatcher.Count()))
	}

	roleMatcher, err := metadata.NewRoleMatcher(cfg.Metadata.Roles.Path, logger)
	if err != nil {
		logger.Warn("Failed to load roles, using empty matcher", zap.Error(err))
		roleMatcher = metadata.NewEmptyRoleMatcher(logger)
	} else {
		logger.Info("Roles loaded",
			zap.String("path", cfg.Metadata.Roles.Path),
			zap.Int("count", roleMatcher.Count()))
	}

	// Initialize topology (optional)
	var networkTopology *topology.Topology
	if cfg.Topology.Enabled {
		networkTopology, err = topology.Load(cfg.Topology.Path)
		if err != nil {
			logger.Error("Failed to load enabled topology", zap.Error(err))
			_ = logger.Sync()
			os.Exit(1)
		} else {
			logger.Info("Topology loaded",
				zap.Int("devices", networkTopology.DeviceCount()),
				zap.String("type", networkTopology.GetTopologyType()))
		}
	} else {
		networkTopology = topology.NewTopology()
	}

	// Create context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fatal-error propagation for CRITICAL components (loss collector, HTTP
	// server). When a critical component dies, we record the first error, cancel
	// the context to trigger graceful shutdown, and exit non-zero at the end so
	// a supervisor (systemd Restart=on-failure) restarts us. Non-critical
	// components (conntrack, bandwidth, latency, dns, discovery, pollers) only
	// log and never call setFatal.
	var (
		fatalMu  sync.Mutex
		fatalErr error
	)
	setFatal := func(err error) {
		fatalMu.Lock()
		if fatalErr == nil {
			fatalErr = err
		}
		fatalMu.Unlock()
		cancel()
	}
	var discoveryService *discovery.DiscoveryService
	var discoveryMu sync.RWMutex

	// Create metrics exporter with cardinality controls.
	exporter := metrics.NewExporterWithConfig(
		cfg.Metrics.Name, locationMatcher, roleMatcher, logger,
		prometheus.DefaultRegisterer,
		metrics.CardinalityConfig{
			Level:      cfg.Metrics.Cardinality.Level,
			MaxSeries:  cfg.Metrics.Cardinality.MaxSeries,
			LabelNames: cfg.Metrics.LabelNames(),
		},
	)
	exporter.SetTTL(cfg.TTL())
	prometheus.MustRegister(buildInfo.Collector())
	// Periodic TTL cleanup: the raw CounterVec is registered (not the exporter),
	// so scrapes never trigger Collect/cleanupOld — run a janitor instead.
	exporter.StartJanitor(ctx, time.Minute)
	if cfg.IRQAffinity.Enabled {
		irqCollector := irqaffinity.New(irqaffinity.Options{Interval: cfg.IRQAffinity.IntervalDuration(), BusyThreshold: cfg.IRQAffinity.BusyThreshold}, logger, prometheus.DefaultRegisterer)
		go func() {
			if err := irqCollector.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("IRQ affinity collector stopped", zap.Error(err))
			}
		}()
	}

	var (
		unknownTracker        *metadata.UnknownTracker
		unknownMetricsHandler http.Handler
	)
	if cfg.Metadata.Unknown.Enabled {
		unknownTracker = metadata.NewUnknownTracker(
			locationMatcher,
			roleMatcher,
			cfg.Metadata.Unknown.TTLDuration(),
			cfg.Metadata.Unknown.MaxIPs,
			prometheus.DefaultRegisterer,
		)
		unknownRegistry := prometheus.NewRegistry()
		unknownRegistry.MustRegister(unknownTracker)
		unknownMetricsHandler = promhttp.HandlerFor(unknownRegistry, promhttp.HandlerOpts{
			EnableOpenMetrics: true,
		})
		unknownTracker.StartJanitor(ctx, time.Minute)
	}
	retransmits := &retransmitRecorder{exporter: exporter, unknown: unknownTracker}

	// Create metadata status API
	metadataAPI := metadata.NewMetadataStatusAPI()
	metadataAPI.RegisterCounter("locations", locationMatcher)
	metadataAPI.RegisterCounter("roles", roleMatcher)
	// Topology uses DeviceCount() instead of Count(), wrap it
	metadataAPI.RegisterCounter("topology", &topologyCounter{topology: networkTopology})
	registerMetadataSources(metadataAPI, cfg)

	// Start HTTP pollers for metadata updates (if configured)
	// Each poller runs independently and updates its file periodically
	// First poll happens 30 seconds after startup, then at configured intervals
	if cfg.Metadata.Locations.UpdateSource != nil {
		locationsPoller := metadata.NewHTTPPoller(
			metadata.HTTPPollerConfig{
				Name:     "locations",
				URL:      cfg.Metadata.Locations.UpdateSource.URL,
				Interval: cfg.Metadata.Locations.UpdateSource.PollIntervalDuration(),
				Timeout:  cfg.Metadata.Locations.UpdateSource.TimeoutDuration(),
				FilePath: cfg.Metadata.Locations.Path,
			},
			logger,
			prometheus.DefaultRegisterer,
		)
		locationsPoller.SetValidator(metadata.LocationsValidator)
		locationsPoller.SetReloadFunc(func() error {
			if err := reloadLocationMetadata(
				cfg.Metadata.Locations.Path,
				locationMatcher,
				roleMatcher,
				exporter,
			); err != nil {
				return err
			}
			if unknownTracker != nil {
				unknownTracker.Reconcile()
			}
			return nil
		})
		metadataAPI.RegisterPoller("locations", locationsPoller)
		go locationsPoller.Run(ctx)

		logger.Info("HTTP update source enabled for locations",
			zap.String("url", cfg.Metadata.Locations.UpdateSource.URL),
			zap.Duration("interval", cfg.Metadata.Locations.UpdateSource.PollIntervalDuration()))
	}

	if cfg.Metadata.Roles.UpdateSource != nil {
		rolesPoller := metadata.NewHTTPPoller(
			metadata.HTTPPollerConfig{
				Name:     "roles",
				URL:      cfg.Metadata.Roles.UpdateSource.URL,
				Interval: cfg.Metadata.Roles.UpdateSource.PollIntervalDuration(),
				Timeout:  cfg.Metadata.Roles.UpdateSource.TimeoutDuration(),
				FilePath: cfg.Metadata.Roles.Path,
			},
			logger,
			prometheus.DefaultRegisterer,
		)
		rolesPoller.SetValidator(metadata.RolesValidator)
		rolesPoller.SetReloadFunc(func() error {
			if err := reloadRoleMetadata(
				cfg.Metadata.Roles.Path,
				locationMatcher,
				roleMatcher,
				exporter,
			); err != nil {
				return err
			}
			if unknownTracker != nil {
				unknownTracker.Reconcile()
			}
			return nil
		})
		metadataAPI.RegisterPoller("roles", rolesPoller)
		go rolesPoller.Run(ctx)

		logger.Info("HTTP update source enabled for roles",
			zap.String("url", cfg.Metadata.Roles.UpdateSource.URL),
			zap.Duration("interval", cfg.Metadata.Roles.UpdateSource.PollIntervalDuration()))
	}

	if cfg.Metadata.Topology.UpdateSource != nil && cfg.Topology.Enabled {
		topologyPoller := metadata.NewHTTPPoller(
			metadata.HTTPPollerConfig{
				Name:     "topology",
				URL:      cfg.Metadata.Topology.UpdateSource.URL,
				Interval: cfg.Metadata.Topology.UpdateSource.PollIntervalDuration(),
				Timeout:  cfg.Metadata.Topology.UpdateSource.TimeoutDuration(),
				FilePath: cfg.Metadata.Topology.Path,
			},
			logger,
			prometheus.DefaultRegisterer,
		)
		topologyPoller.SetValidator(metadata.TopologyValidator)
		topologyPoller.SetReloadFunc(func() error {
			return networkTopology.Reload(cfg.Metadata.Topology.Path)
		})
		metadataAPI.RegisterPoller("topology", topologyPoller)
		go topologyPoller.Run(ctx)

		logger.Info("HTTP update source enabled for topology",
			zap.String("url", cfg.Metadata.Topology.UpdateSource.URL),
			zap.Duration("interval", cfg.Metadata.Topology.UpdateSource.PollIntervalDuration()))
	}

	reloadManager := reload.NewManager(func() error {
		logger.Info("Reloading configuration")

		newCfg, err := config.Load(*configPath)
		if err != nil {
			return fmt.Errorf("loading configuration: %w", err)
		}
		// Only file contents are reloadable. Reconfiguring long-lived pollers,
		// collectors or HTTP listeners requires a restart, never a partial reload.
		if !reflect.DeepEqual(cfg, newCfg) {
			return fmt.Errorf("configuration changes require restart; reload only refreshes metadata contents")
		}
		stagedLocations, err := metadata.NewLocationMatcher(newCfg.Metadata.Locations.Path, logger)
		if err != nil {
			return fmt.Errorf("staging locations: %w", err)
		}
		stagedRoles, err := metadata.NewRoleMatcher(newCfg.Metadata.Roles.Path, logger)
		if err != nil {
			return fmt.Errorf("staging roles: %w", err)
		}
		var stagedTopology *topology.Topology
		if newCfg.Topology.Enabled {
			stagedTopology, err = topology.Load(newCfg.Topology.Path)
			if err != nil {
				return fmt.Errorf("staging topology: %w", err)
			}
		}
		exporter.ReplaceMetadata(stagedLocations, stagedRoles)
		if stagedTopology != nil {
			networkTopology.ReplaceFrom(stagedTopology)
		}

		discoveryMu.RLock()
		service := discoveryService
		discoveryMu.RUnlock()
		if service != nil {
			service.SetTopology(networkTopology)
		}
		if unknownTracker != nil {
			unknownTracker.Reconcile()
		}

		logger.Info("Configuration reloaded successfully")
		return nil
	})

	// Setup signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// Signal handler goroutine - runs for the entire lifetime
	go func() {
		for sig := range sigChan {
			switch sig {
			case syscall.SIGHUP:
				logger.Info("SIGHUP received, reloading configuration")
				go func() {
					if err := reloadManager.Reload(); err != nil {
						logger.Error("Failed to reload configuration", zap.Error(err))
					}
				}()
				// Continue listening for more signals
			default:
				logger.Info("Received signal, shutting down", zap.String("signal", sig.String()))
				cancel()
				signal.Stop(sigChan)
				return
			}
		}
	}()

	// Create discovery service with traceroute
	if cfg.Discovery.Traceroute.Enabled {
		// Parse interval
		interval, err := time.ParseDuration(cfg.Discovery.Traceroute.Interval)
		if err != nil {
			logger.Warn("Invalid traceroute interval, using default",
				zap.String("interval", cfg.Discovery.Traceroute.Interval),
				zap.Duration("default", 5*time.Minute))
			interval = 5 * time.Minute
		}

		// Create cache and loss tracker
		cache := discovery.NewPathCache(cfg.TTL(), 1000)
		lossTracker := discovery.NewLossTracker(cfg.TTL())
		lossTracker.StartCleanup(ctx.Done(), time.Minute)
		prometheus.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "netmon_discovery_pairs_evicted_total", Help: "Loss pairs evicted by the cardinality limit."}, func() float64 { return float64(lossTracker.Evictions()) }))

		probeTimeout, err := time.ParseDuration(cfg.Discovery.Traceroute.Timeout)
		if err != nil {
			logger.Error("Invalid traceroute timeout", zap.Error(err))
			os.Exit(1)
		}
		tracerouter, err := discovery.NewPacketPathTracerouter(&discovery.TracerouteConfig{
			MaxHops: cfg.Discovery.Traceroute.MaxHops, Timeout: probeTimeout,
			ProbesPerHop: cfg.Discovery.Traceroute.ProbesPerHop, StartTTL: 1,
			Protocol: cfg.Discovery.Traceroute.Protocol,
		}, logger, 4)
		if err != nil {
			logger.Error("Failed to initialize traceroute", zap.Error(err))
			os.Exit(1)
		}

		service := discovery.NewDiscoveryService(
			tracerouter,
			cache,
			lossTracker,
			cfg.Discovery.Traceroute.TopN,
			cfg.Discovery.Traceroute.Mode,
			interval,
		)
		discoveryMetrics := discovery.NewMetrics(prometheus.DefaultRegisterer, 1000)
		discoveryMetrics.StartJanitor(ctx)
		service.SetMetrics(discoveryMetrics)
		service.SetTopology(networkTopology)
		service.StartPeriodicDiscovery(ctx)
		discoveryMu.Lock()
		discoveryService = service
		discoveryMu.Unlock()
		retransmits.discovery = service

		logger.Info("Discovery service initialized",
			zap.Int("top_n", cfg.Discovery.Traceroute.TopN),
			zap.String("mode", cfg.Discovery.Traceroute.Mode))
	}

	// Readiness state: /ready reports 200 only once the loss collector is
	// actually consuming events, and flips back to 503 when it stops.
	healthState := health.NewState()

	// Select the TCP-loss data source: eBPF tracepoint (production) or the
	// legacy trace_pipe text scraper (fallback/debug).
	type lossCollector interface {
		Run(ctx context.Context) error
		SetReadyFunc(func())
	}
	var (
		lc                lossCollector
		collectorMetrics  *collector.CollectorMetrics
		lossCollectorDone chan struct{}
	)

	switch cfg.Global.LossSource {
	case "tracepipe":
		logger.Warn("Using legacy trace_pipe loss source (not recommended for production)")
		collectorMetrics = collector.NewCollectorMetrics(prometheus.DefaultRegisterer, logger, "trace_pipe")
		lc = collector.NewTracePipeCollector(cfg.Global.TracePipePath, retransmits, logger, collectorMetrics)
	default: // "ebpf"
		collectorMetrics = collector.NewCollectorMetrics(prometheus.DefaultRegisterer, logger, "ebpf")
		ec, err := losscollector.NewEBPFLossCollector(retransmits, logger, losscollector.Options{
			RingBufferBytes: cfg.Global.LossRingBufferBytes,
		})
		if err != nil {
			logger.Error("FATAL: failed to init eBPF loss collector", zap.Error(err))
			setFatal(err)
		} else {
			ec.SetMetrics(collectorMetrics)
			lc = ec
		}
	}

	if lc != nil {
		lossCollectorDone = make(chan struct{})
		lc.SetReadyFunc(func() {
			collectorMetrics.SetUp(true)
			healthState.SetCollectorReady(true)
		})
		go func() {
			defer close(lossCollectorDone)
			err := lc.Run(ctx)
			// Collector stopped (error or shutdown): no longer collecting data.
			collectorMetrics.SetUp(false)
			healthState.SetCollectorReady(false)
			if err != nil && !errors.Is(err, context.Canceled) {
				// The loss collector is critical — its failure must take down the
				// process so it gets restarted rather than running blind.
				logger.Error("FATAL: loss collector stopped", zap.Error(err))
				setFatal(err)
			}
		}()
	}

	// Start connection tracker (Linux only)
	var connTracker *conntrack.Tracker
	if cfg.Connections.Enabled {
		connCfg := conntrack.Config{
			TrackIncoming:         cfg.Connections.TrackIncoming,
			TrackOutgoing:         cfg.Connections.TrackOutgoing,
			TrackCloses:           true,
			FilterPorts:           cfg.Connections.FilterPorts,
			Registerer:            prometheus.DefaultRegisterer,
			SYNTimeout:            30 * time.Second,
			EventBufferSize:       cfg.Connections.EventBufferSize,
			StateTTL:              cfg.Connections.StateTTLDuration(),
			CleanupInterval:       cfg.Connections.CleanupIntervalDuration(),
			MaxTrackedConnections: cfg.Connections.MaxTrackedConnections,
			MaxPendingConnections: cfg.Connections.MaxPendingConnections,
		}

		var err error
		connTracker, err = conntrack.NewTracker(connCfg, logger)
		if err != nil {
			logger.Warn("Failed to create connection tracker", zap.Error(err))
		} else {
			go func() {
				if err := connTracker.Run(ctx); err != nil {
					logger.Error("Connection tracker error", zap.Error(err))
				}
			}()
			logger.Info("Connection tracker started",
				zap.Bool("incoming", cfg.Connections.TrackIncoming),
				zap.Bool("outgoing", cfg.Connections.TrackOutgoing),
				zap.Int("buffer_size", connCfg.EventBufferSize))
		}
	}

	var bwMonitor *bandwidth.Monitor
	var latencyMonitor *latency.Monitor
	var dnsMonitor *dns.Monitor
	// Start bandwidth monitor (optional)
	if cfg.Bandwidth.Enabled {
		bwMonitor = bandwidth.NewMonitor(cfg.Bandwidth, logger)
		go func() {
			if err := bwMonitor.Run(ctx); err != nil {
				logger.Error("Bandwidth monitor error", zap.Error(err))
			}
		}()
		logger.Info("Bandwidth monitor started",
			zap.Strings("interfaces", cfg.Bandwidth.Interfaces),
			zap.Duration("interval", cfg.Bandwidth.IntervalDuration()))
	}

	// Start latency monitor (optional)
	if cfg.Latency.Enabled {
		latencyMonitor = latency.NewMonitor(cfg.Latency, logger)
		go func() {
			if err := latencyMonitor.Run(ctx); err != nil {
				logger.Error("Latency monitor error", zap.Error(err))
			}
		}()
		logger.Info("Latency monitor started",
			zap.Strings("targets", cfg.Latency.Targets),
			zap.Duration("interval", cfg.Latency.IntervalDuration()))
	}

	// Start DNS monitor (optional)
	if cfg.DNS.Enabled {
		dnsMonitor = dns.NewMonitor(cfg.DNS, logger)
		go func() {
			if err := dnsMonitor.Run(ctx); err != nil {
				logger.Error("DNS monitor error", zap.Error(err))
			}
		}()
		logger.Info("DNS monitor started",
			zap.Strings("interfaces", cfg.DNS.Interfaces),
			zap.Int("port", cfg.DNS.Port),
			zap.Duration("interval", cfg.DNS.IntervalDuration()))
	}

	// Start HTTP server for metrics and API
	mux := http.NewServeMux()

	// Helper to wrap handlers with optional auth
	requireAuth := func(handler http.Handler) http.Handler {
		return requireAuthMiddleware(handler, cfg.Global.AuthToken)
	}

	mux.Handle("/api/v1/monitoring", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		result := map[string]interface{}{}
		if bwMonitor != nil {
			result["bandwidth"] = bwMonitor.GetAllStats()
		}
		if latencyMonitor != nil {
			result["latency"] = latencyMonitor.GetAllResults()
		}
		if dnsMonitor != nil {
			result["dns"] = dnsMonitor.GetAllResults()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})))

	// Prometheus metrics endpoint (protected if auth token is set)
	metricsHandler := promhttp.HandlerFor(
		prometheus.DefaultGatherer,
		promhttp.HandlerOpts{
			EnableOpenMetrics: true,
		},
	)
	mux.Handle("/metrics", requireAuth(metricsHandler))
	if unknownTracker != nil {
		mux.Handle("/metrics/metadata/unknown", requireAuth(unknownMetricsHandler))
	}

	// Health and ready endpoints (NEVER protected by auth).
	// /health is liveness (always 200 while serving); /ready is readiness
	// (200 only when the loss collector is running, else 503).
	mux.HandleFunc("/health", healthState.LivenessHandler())
	mux.HandleFunc("/ready", healthState.ReadinessHandler())

	// Running build information (protected with the other API endpoints).
	mux.Handle("/api/v1/version", requireAuth(buildInfo.Handler()))
	logger.Info("Version API enabled", zap.String("endpoint", "GET /api/v1/version"))

	// Discovery API endpoints (protected if auth token is set)
	if discoveryService != nil {
		discoveryMux := discoveryService.HTTPHandler()
		discovery.RegisterHTTPHandlers(mux, requireAuth(discoveryMux))

		logger.Info("Discovery API enabled",
			zap.String("endpoints", "/api/v1/discover, /api/v1/discover/top, /api/v1/loss/top"))
	}

	// Metadata status API endpoint (protected if auth token is set)
	mux.Handle("/api/v1/metadata/", requireAuth(metadataAPI.HTTPHandler()))
	logger.Info("Metadata API enabled",
		zap.String("endpoints", "GET /api/v1/metadata/status, POST /api/v1/metadata/refresh"))
	if unknownTracker != nil {
		mux.Handle("/api/v1/metadata/unknown", requireAuth(unknownTracker.APIHandler()))
		logger.Info("Unknown metadata inventory enabled",
			zap.String("api_endpoint", "GET /api/v1/metadata/unknown"),
			zap.String("metrics_endpoint", "GET /metrics/metadata/unknown"),
			zap.Duration("ttl", cfg.Metadata.Unknown.TTLDuration()),
			zap.Int("max_ips", cfg.Metadata.Unknown.MaxIPs))
	}

	// Configuration reload endpoint (protected if auth token is set)
	mux.Handle("/api/v1/config/", requireAuth(reloadManager.HTTPHandler()))
	logger.Info("Configuration API enabled",
		zap.String("endpoint", "POST /api/v1/config/reload"))

	// Connection tracking API endpoints (protected if auth token is set)
	if connTracker != nil {
		connAPI := conntrack.NewAPI(connTracker)
		connMux := connAPI.HTTPHandler()
		mux.Handle("/api/v1/conntrack/", requireAuth(connMux))

		logger.Info("Connection tracking API enabled",
			zap.String("endpoints", "/api/v1/conntrack/connections, /api/v1/conntrack/stats"))
	}

	server := &http.Server{
		Addr:              net.JoinHostPort(cfg.Global.MetricsAddr, strconv.Itoa(cfg.Global.MetricsPort)),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Info("Starting HTTP server", zap.Int("port", cfg.Global.MetricsPort))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// The HTTP server (metrics + API) is critical — bind failures etc.
			// must take down the process.
			logger.Error("FATAL: HTTP server error", zap.Error(err))
			setFatal(err)
		}
	}()

	logger.Info("Network Monitor started",
		zap.Int("port", cfg.Global.MetricsPort),
		zap.String("loss_source", cfg.Global.LossSource),
		zap.String("trace_pipe", cfg.Global.TracePipePath),
		zap.Bool("discovery", cfg.Discovery.Traceroute.Enabled),
		zap.Bool("bandwidth", cfg.Bandwidth.Enabled),
		zap.Bool("latency", cfg.Latency.Enabled),
		zap.Bool("dns", cfg.DNS.Enabled))

	// Wait for context cancellation
	<-ctx.Done()

	// Graceful shutdown
	logger.Info("Shutting down...")
	healthState.SetCollectorReady(false)

	// Stop discovery service
	if discoveryService != nil {
		discoveryService.Stop()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if lossCollectorDone != nil {
		select {
		case <-lossCollectorDone:
		case <-shutdownCtx.Done():
			logger.Warn("Timed out waiting for the loss collector to stop")
		}
	}

	// Shutdown HTTP server.
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("Server shutdown error", zap.Error(err))
	}

	logger.Info("Network Monitor stopped")

	// If a critical component failed, exit non-zero so a supervisor restarts us.
	// os.Exit skips deferred logger.Sync(), so flush explicitly first.
	fatalMu.Lock()
	fe := fatalErr
	fatalMu.Unlock()
	if fe != nil {
		logger.Error("Exiting with non-zero status due to fatal component failure", zap.Error(fe))
		_ = logger.Sync()
		os.Exit(1)
	}
}

func initLogger(cfg *config.Config) (*zap.Logger, error) {
	var zapCfg zap.Config

	switch cfg.Logging.Format {
	case "json":
		zapCfg = zap.NewProductionConfig()
	default:
		zapCfg = zap.NewDevelopmentConfig()
	}

	switch cfg.Logging.Level {
	case "debug":
		zapCfg.Level = zap.NewAtomicLevelAt(zap.DebugLevel)
	case "info":
		zapCfg.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	case "warn":
		zapCfg.Level = zap.NewAtomicLevelAt(zap.WarnLevel)
	case "error":
		zapCfg.Level = zap.NewAtomicLevelAt(zap.ErrorLevel)
	}

	if cfg.Logging.OutputPath != "" {
		zapCfg.OutputPaths = []string{cfg.Logging.OutputPath}
	}
	return zapCfg.Build()
}

// topologyCounter wraps topology.Topology to implement CounterProvider
type topologyCounter struct {
	topology *topology.Topology
}

func (t *topologyCounter) Count() int {
	if t.topology == nil {
		return 0
	}
	return t.topology.DeviceCount()
}

func registerMetadataSources(api *metadata.MetadataStatusAPI, cfg *config.Config) {
	register := func(name string, source config.FileMetadataConfig, enabled bool) {
		url := ""
		if source.UpdateSource != nil {
			url = source.UpdateSource.URL
		}
		api.RegisterSource(name, metadata.SourceConfig{
			FilePath: source.Path,
			HTTPURL:  url,
			Enabled:  enabled,
		})
	}

	register("locations", cfg.Metadata.Locations, cfg.Metadata.Locations.UpdateSource != nil)
	register("roles", cfg.Metadata.Roles, cfg.Metadata.Roles.UpdateSource != nil)
	topologySource := cfg.Metadata.Topology
	topologySource.Path = cfg.Topology.Path
	register("topology", topologySource,
		cfg.Topology.Enabled && cfg.Metadata.Topology.UpdateSource != nil)
}

// reloadLocationMetadata refreshes both the matcher and every active loss
// series. Without the exporter refresh, events observed before and after an
// HTTP metadata update are exposed as separate Prometheus series until TTL
// cleanup removes the old label set.
func reloadLocationMetadata(
	path string,
	locationMatcher *metadata.LocationMatcher,
	roleMatcher *metadata.RoleMatcher,
	exporter *metrics.Exporter,
) error {
	staged, err := metadata.NewLocationMatcher(path, zap.NewNop())
	if err != nil {
		return err
	}
	exporter.ReplaceMetadata(staged, nil)
	return nil
}

// reloadRoleMetadata applies the same reconciliation for role updates.
func reloadRoleMetadata(
	path string,
	locationMatcher *metadata.LocationMatcher,
	roleMatcher *metadata.RoleMatcher,
	exporter *metrics.Exporter,
) error {
	staged, err := metadata.NewRoleMatcher(path, zap.NewNop())
	if err != nil {
		return err
	}
	exporter.ReplaceMetadata(nil, staged)
	return nil
}
