package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/absmach/propeller"
	"github.com/absmach/propeller/manager"
	"github.com/absmach/propeller/manager/api"
	"github.com/absmach/propeller/manager/engine"
	"github.com/absmach/propeller/manager/middleware"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/mqtt"
	"github.com/absmach/propeller/pkg/plugin"
	"github.com/absmach/propeller/pkg/scheduler"
	pkgserver "github.com/absmach/propeller/pkg/server"
	"github.com/absmach/propeller/pkg/storage"
	"github.com/absmach/propeller/pkg/telemetry"
	"github.com/caarlos0/env/v11"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sync/errgroup"
)

const (
	svcName         = "manager"
	defHTTPPort     = "7070"
	envPrefixHTTP   = "MANAGER_HTTP_"
	configPath      = "config.toml"
	shutdownTimeout = 30 * time.Second
)

type config struct {
	ExecutionFile     string `env:"MANAGER_EXECUTION_FILE"`
	ExecutionAuthFile string `env:"MANAGER_EXECUTION_AUTH_FILE"`

	LogLevel        string        `env:"MANAGER_LOG_LEVEL"              envDefault:"info"`
	MQTTAddress     string        `env:"MANAGER_MQTT_ADDRESS"           envDefault:"tcp://localhost:1883"`
	MQTTQoS         uint8         `env:"MANAGER_MQTT_QOS"               envDefault:"2"`
	MQTTTimeout     time.Duration `env:"MANAGER_MQTT_TIMEOUT"           envDefault:"30s"`
	MQTTTLSCAPath   string        `env:"MANAGER_MQTT_TLS_CA_CERT"`
	MQTTTLSCertPath string        `env:"MANAGER_MQTT_TLS_CLIENT_CERT"`
	MQTTTLSKeyPath  string        `env:"MANAGER_MQTT_TLS_CLIENT_KEY"`
	MQTTTLSInsecure bool          `env:"MANAGER_MQTT_TLS_INSECURE_SKIP_VERIFY"`
	TenantID        string        `env:"MANAGER_TENANT_ID"`
	ChannelID       string        `env:"MANAGER_CHANNEL_ID"`
	EntityID        string        `env:"MANAGER_ENTITY_ID"`
	APIKey          string        `env:"MANAGER_API_KEY"`
	CoordinatorURL  string        `env:"MANAGER_COORDINATOR_URL"`
	Server          pkgserver.Config
	OTELURL         url.URL `env:"MANAGER_OTEL_URL"`
	TraceRatio      float64 `env:"MANAGER_TRACE_RATIO" envDefault:"0"`
	PluginDir       string  `env:"MANAGER_PLUGIN_DIR"`
}

func main() {
	exitCode := 0
	defer func() {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	}()

	cfg := config{}
	if err := env.Parse(&cfg); err != nil {
		log.Printf("failed to load configuration : %s", err.Error())
		exitCode = 1

		return
	}

	if err := ensureManagerCredentials(&cfg); err != nil {
		log.Printf("%s", err.Error())
		exitCode = 1

		return
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		log.Printf("failed to parse log level: %s", err.Error())
		exitCode = 1

		return
	}
	logHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
	})
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	g, ctx := errgroup.WithContext(ctx)

	runtimeCfg, err := loadSettings(ctx, cfg)
	if err != nil {
		logger.Error("failed to configure Manager", slog.Any("error", err))
		exitCode = 1

		return
	}

	tp, shutdown, err := initTracerProvider(ctx, cfg, logger)
	if err != nil {
		exitCode = 1

		return
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdown(shutdownCtx)
	}()
	tracer := tp.Tracer(svcName)

	mqttPubSub, err := managerPubSub(cfg, logger)
	if err != nil {
		logger.Error("failed to initialize mqtt pubsub", slog.String("error", err.Error()))
		exitCode = 1

		return
	}

	repos, err := storage.NewRepositoriesContext(ctx, runtimeCfg.storage)
	if err != nil {
		logger.Error("failed to initialize storage", slog.String("error", err.Error()))
		exitCode = 1

		return
	}
	if repos.Closer != nil {
		defer func() {
			if err := repos.Closer.Close(); err != nil {
				logger.Error("database close error", slog.Any("error", err))
			}
		}()
	}

	if repos.Execution != nil {
		context.AfterFunc(ctx, repos.Execution.StopClaims)
		defer repos.Execution.StopClaims()
	}

	var runtime *engine.Engine
	if cfg.ExecutionFile != "" {
		runtime, err = engine.Load(ctx, cfg.ExecutionFile, repos.ExecutionDB, repos.Execution, runtimeCfg.authority, logger)
		if err != nil {
			logger.Error("failed to configure Manager execution services")
			exitCode = 1

			return
		}
	}

	pluginRegistry, err := plugin.LoadDirectory(ctx, cfg.PluginDir, logger)
	if err != nil {
		logger.Error("failed to load plugins", slog.String("error", err.Error()))
		exitCode = 1

		return
	}
	defer func() {
		if err := pluginRegistry.Close(context.Background()); err != nil {
			logger.Error("plugin registry close error", slog.Any("error", err))
		}
	}()

	svc, cronScheduler, workflowCoordinator := manager.NewService(
		repos,
		scheduler.NewRoundRobin(),
		mqttPubSub,
		cfg.TenantID,
		cfg.ChannelID,
		cfg.CoordinatorURL,
		logger,
		pluginRegistry,
	)
	svc = middleware.Plugin(pluginRegistry, logger, svc)
	svc = middleware.Logging(logger, svc)
	svc = middleware.Tracing(tracer, svc)
	counter, latency := telemetry.MakeMetrics(svcName, "api")
	svc = middleware.Metrics(counter, latency, svc)
	cronScheduler.SetService(svc)
	workflowCoordinator.SetService(svc)

	if err := svc.Subscribe(ctx); err != nil {
		logger.Error("failed to subscribe to manager channel", slog.String("error", err.Error()))
		exitCode = 1

		return
	}

	if err := svc.RecoverInterruptedTasks(ctx); err != nil {
		logger.Warn("failed to recover interrupted tasks from previous run", slog.Any("error", err))
	}

	handler, err := managerHandler(svc, logger, cfg, runtimeCfg, runtime)
	if err != nil {
		logger.Error("failed to configure private execution routes")
		exitCode = 1

		return
	}
	if runtime != nil {
		g.Go(func() error { return runtime.Start(ctx) })
	}
	g.Go(func() error {
		return cronScheduler.Start(ctx)
	})

	hs := pkgserver.NewServer(ctx, stop, svcName, runtimeCfg.server, handler, logger)

	g.Go(func() error {
		return hs.Start()
	})

	g.Go(func() error {
		return pkgserver.StopSignalHandler(ctx, stop, logger, svcName, hs)
	})

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error(fmt.Sprintf("%s service exited with error: %s", svcName, err))
		exitCode = 1
	}

	logger.Info("initiating graceful shutdown")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := svc.Shutdown(shutdownCtx); err != nil {
		logger.Error("service shutdown error", slog.Any("error", err))
	}

	if err := mqttPubSub.Disconnect(shutdownCtx); err != nil {
		logger.Error("mqtt disconnect error", slog.Any("error", err))
	}

	logger.Info("graceful shutdown complete")
}

func ensureManagerCredentials(cfg *config) error {
	if cfg.TenantID == "" || cfg.EntityID == "" || cfg.APIKey == "" || cfg.ChannelID == "" {
		_, err := os.Stat(configPath)
		switch err {
		case nil:
			conf, err := propeller.LoadConfig(configPath)
			if err != nil {
				return fmt.Errorf("failed to load TOML configuration: %w", err)
			}
			cfg.TenantID = conf.Manager.TenantID
			cfg.EntityID = conf.Manager.EntityID
			cfg.APIKey = conf.Manager.APIKey
			cfg.ChannelID = conf.Manager.ChannelID
		default:
			return fmt.Errorf("failed to load TOML configuration: %w", err)
		}
	}

	if cfg.TenantID == "" || cfg.ChannelID == "" || cfg.EntityID == "" || cfg.APIKey == "" {
		return errors.New("MANAGER_TENANT_ID, MANAGER_CHANNEL_ID, MANAGER_ENTITY_ID, and MANAGER_API_KEY must be set")
	}

	return nil
}

func initTracerProvider(ctx context.Context, cfg config, logger *slog.Logger) (trace.TracerProvider, func(context.Context), error) {
	switch cfg.OTELURL {
	case url.URL{}:
		return noop.NewTracerProvider(), func(context.Context) {}, nil
	default:
		sdktp, err := telemetry.NewTracerProvider(ctx, svcName, cfg.OTELURL, "", cfg.TraceRatio)
		if err != nil {
			logger.Error("failed to initialize opentelemetry", slog.String("error", err.Error()))

			return nil, nil, err
		}
		otel.SetTracerProvider(sdktp)
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

		return sdktp, func(ctx context.Context) {
			if err := sdktp.Shutdown(ctx); err != nil {
				logger.Error("error shutting down tracer provider", slog.Any("error", err))
			}
		}, nil
	}
}

type settings struct {
	storage   storage.Config
	server    pkgserver.Config
	authority *authz.Authority
}

func loadSettings(ctx context.Context, cfg config) (settings, error) {
	s := settings{server: pkgserver.Config{Port: defHTTPPort}}
	if err := env.Parse(&s.storage); err != nil {
		return settings{}, fmt.Errorf("storage configuration: %w", err)
	}
	if err := env.ParseWithOptions(&s.server, env.Options{Prefix: envPrefixHTTP}); err != nil {
		return settings{}, fmt.Errorf("HTTP configuration: %w", err)
	}
	if cfg.ExecutionFile != "" && !s.storage.DurableExecution {
		return settings{}, errors.New("MANAGER_EXECUTION_FILE requires durable execution")
	}
	if s.storage.DurableExecution {
		// Authorization decisions are recorded even at a higher operational log level.
		audit := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		authority, err := executionAuthority(ctx, &s.server, cfg.ExecutionAuthFile, audit)
		if err != nil {
			return settings{}, fmt.Errorf("durable execution requires private HTTP and a valid MANAGER_EXECUTION_AUTH_FILE: %w", err)
		}
		s.authority = authority
	}

	return s, nil
}

// Validate before connecting to the broker, opening storage or starting work.
// Loopback may use local HTTP. A private network listener requires TLS.
func executionAuthority(ctx context.Context, server *pkgserver.Config, file string, logger *slog.Logger) (*authz.Authority, error) {
	if server.Host == "localhost" {
		server.Host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(server.Hostname())
	local := ip.IsLoopback()
	if !local && (err != nil || !ip.IsPrivate() || server.CertFile == "" || server.KeyFile == "") {
		return nil, errors.New("bind Manager administration to loopback or a private IP with TLS")
	}

	return authz.Load(ctx, file, logger)
}

// The private operator API is installed only with a validated deployment.
func managerHandler(svc manager.Service, logger *slog.Logger, cfg config, settings settings, runtime *engine.Engine) (http.Handler, error) {
	if !settings.storage.DurableExecution {
		return api.MakeHandler(svc, logger, cfg.EntityID), nil
	}
	legacy := api.MakePrivateHandler(svc, logger, cfg.EntityID, cfg.TenantID, settings.authority)
	if runtime == nil {
		return legacy, nil
	}

	return api.WithExecution(legacy, runtime.Operations())
}

func managerPubSub(cfg config, logger *slog.Logger) (mqtt.PubSub, error) {
	var mqttTLS *mqtt.TLSConfig
	if cfg.MQTTTLSCAPath != "" || cfg.MQTTTLSCertPath != "" || cfg.MQTTTLSKeyPath != "" || cfg.MQTTTLSInsecure {
		mqttTLS = &mqtt.TLSConfig{
			CAPath:             cfg.MQTTTLSCAPath,
			CertPath:           cfg.MQTTTLSCertPath,
			KeyPath:            cfg.MQTTTLSKeyPath,
			InsecureSkipVerify: cfg.MQTTTLSInsecure,
		}
	}

	return mqtt.NewPubSub(cfg.MQTTAddress, cfg.MQTTQoS, cfg.EntityID, cfg.EntityID, cfg.APIKey, cfg.TenantID, cfg.ChannelID, cfg.MQTTTimeout, logger, mqttTLS)
}
