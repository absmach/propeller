package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/absmach/propeller"
	"github.com/absmach/propeller/pkg/mqtt"
	"github.com/absmach/propeller/pkg/telemetry"
	"github.com/absmach/propeller/proxy"
	"github.com/caarlos0/env/v11"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sync/errgroup"
)

const (
	svcName         = "proxy"
	configPath      = "config.toml"
	shutdownTimeout = 5 * time.Second
)

type config struct {
	LogLevel        string        `env:"PROXY_LOG_LEVEL"               envDefault:"info"`
	MQTTAddress     string        `env:"PROXY_MQTT_ADDRESS"            envDefault:"tcp://localhost:1883"`
	MQTTTimeout     time.Duration `env:"PROXY_MQTT_TIMEOUT"            envDefault:"30s"`
	MQTTQoS         byte          `env:"PROXY_MQTT_QOS"                envDefault:"2"`
	MQTTTLSCAPath   string        `env:"PROXY_MQTT_TLS_CA_CERT"`
	MQTTTLSCertPath string        `env:"PROXY_MQTT_TLS_CLIENT_CERT"`
	MQTTTLSKeyPath  string        `env:"PROXY_MQTT_TLS_CLIENT_KEY"`
	MQTTTLSInsecure bool          `env:"PROXY_MQTT_TLS_INSECURE_SKIP_VERIFY"`
	TenantID        string        `env:"PROXY_TENANT_ID"`
	ChannelID       string        `env:"PROXY_CHANNEL_ID"`
	EntityID        string        `env:"PROXY_ENTITY_ID"`
	APIKey          string        `env:"PROXY_API_KEY"`
	HTTPPort        int           `env:"PROXY_HTTP_PORT"              envDefault:"9191"`
	OTELURL         url.URL       `env:"PROXY_OTEL_URL"`
	TraceRatio      float64       `env:"PROXY_TRACE_RATIO"            envDefault:"0"`
	ChunkSize       int           `env:"PROXY_CHUNK_SIZE"             envDefault:"512000"`
	Authenticate    bool          `env:"PROXY_AUTHENTICATE"           envDefault:"false"`
	Token           string        `env:"PROXY_REGISTRY_TOKEN"         envDefault:""`
	Username        string        `env:"PROXY_REGISTRY_USERNAME"      envDefault:""`
	Password        string        `env:"PROXY_REGISTRY_PASSWORD"      envDefault:""`
	RegistryURL     string        `env:"PROXY_REGISTRY_URL,notEmpty"`
}

func main() {
	cfg := config{}
	if err := env.Parse(&cfg); err != nil {
		log.Fatalf("failed to load configuration : %s", err.Error())
	}

	if cfg.TenantID == "" || cfg.EntityID == "" || cfg.APIKey == "" || cfg.ChannelID == "" {
		_, err := os.Stat(configPath)
		switch err {
		case nil:
			conf, err := propeller.LoadConfig(configPath)
			if err != nil {
				log.Fatalf("failed to load TOML configuration: %s", err.Error())
			}
			cfg.TenantID = conf.Proxy.TenantID
			cfg.EntityID = conf.Proxy.EntityID
			cfg.APIKey = conf.Proxy.APIKey
			cfg.ChannelID = conf.Proxy.ChannelID
		default:
			log.Fatalf("failed to load TOML configuration: %s", err.Error())
		}
	}

	if cfg.TenantID == "" || cfg.ChannelID == "" || cfg.EntityID == "" || cfg.APIKey == "" {
		log.Fatal("PROXY_TENANT_ID, PROXY_CHANNEL_ID, PROXY_ENTITY_ID, and PROXY_API_KEY must be set")
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		log.Fatalf("failed to parse log level: %s", err.Error())
	}
	logHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
	})
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	g, ctx := errgroup.WithContext(sigCtx)

	shutdown, err := initTracerProvider(ctx, cfg, logger)
	if err != nil {
		return
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdown(shutdownCtx)
	}()

	var mqttTLS *mqtt.TLSConfig
	if cfg.MQTTTLSCAPath != "" || cfg.MQTTTLSCertPath != "" || cfg.MQTTTLSKeyPath != "" || cfg.MQTTTLSInsecure {
		mqttTLS = &mqtt.TLSConfig{
			CAPath:             cfg.MQTTTLSCAPath,
			CertPath:           cfg.MQTTTLSCertPath,
			KeyPath:            cfg.MQTTTLSKeyPath,
			InsecureSkipVerify: cfg.MQTTTLSInsecure,
		}
	}

	mqttPubSub, err := mqtt.NewPubSub(cfg.MQTTAddress, cfg.MQTTQoS, cfg.EntityID, cfg.EntityID, cfg.APIKey, cfg.TenantID, cfg.ChannelID, cfg.MQTTTimeout, logger, mqttTLS)
	if err != nil {
		logger.Error("failed to initialize mqtt client", slog.Any("error", err))

		return
	}
	defer func() {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := mqttPubSub.Disconnect(disconnectCtx); err != nil {
			slog.Error("failed to disconnect MQTT client", "error", err)
		}
	}()

	httpCfg := proxy.HTTPProxyConfig{
		ChunkSize:    cfg.ChunkSize,
		Authenticate: cfg.Authenticate,
		Token:        cfg.Token,
		Username:     cfg.Username,
		Password:     cfg.Password,
		RegistryURL:  cfg.RegistryURL,
	}

	logger.Info("successfully initialized MQTT and HTTP config")

	service, err := proxy.NewService(ctx, mqttPubSub, cfg.TenantID, cfg.ChannelID, httpCfg, logger)
	if err != nil {
		logger.Error("failed to create proxy service", slog.Any("error", err))

		return
	}

	logger.Info("starting proxy service")

	if err := mqttPubSub.Subscribe(ctx, fmt.Sprintf(proxy.SubTopic, cfg.TenantID, cfg.ChannelID), handle(logger, service.ContainerChan())); err != nil {
		logger.Error("failed to subscribe to container requests", slog.Any("error", err))

		return
	}

	slog.Info("successfully subscribed to topic")

	g.Go(func() error {
		if err := serveHealth(ctx, cfg, logger); err != nil {
			logger.Error("health server exited", slog.Any("error", err))
		}

		return nil
	})

	g.Go(func() error {
		return service.StreamHTTP(ctx)
	})

	g.Go(func() error {
		return service.StreamMQTT(ctx)
	})

	if err := g.Wait(); err != nil {
		logger.Error(fmt.Sprintf("%s service exited with error: %s", svcName, err))
	}
}

func initTracerProvider(ctx context.Context, cfg config, logger *slog.Logger) (func(context.Context), error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	switch cfg.OTELURL {
	case url.URL{}:
		otel.SetTracerProvider(noop.NewTracerProvider())

		return func(context.Context) {}, nil
	default:
		sdktp, err := telemetry.NewTracerProvider(ctx, svcName, cfg.OTELURL, "", cfg.TraceRatio)
		if err != nil {
			logger.Error("failed to initialize opentelemetry", slog.String("error", err.Error()))

			return nil, err
		}
		otel.SetTracerProvider(sdktp)

		return func(ctx context.Context) {
			if err := sdktp.Shutdown(ctx); err != nil {
				logger.Error("error shutting down tracer provider", slog.Any("error", err))
			}
		}, nil
	}
}

func serveHealth(ctx context.Context, cfg config, logger *slog.Logger) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"ok","service":"proxy"}`)
	})
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.HTTPPort),
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
		IdleTimeout:  30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil { //nolint:contextcheck
			logger.Error("health server shutdown error", slog.Any("error", err))
		}
	}()
	logger.Info("health server listening", slog.String("addr", fmt.Sprintf(":%d", cfg.HTTPPort)))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

func handle(logger *slog.Logger, containerChan chan<- proxy.ContainerRequest) func(topic string, msg map[string]any) error {
	return func(topic string, msg map[string]any) error {
		appName, ok := msg["app_name"].(string)
		if !ok {
			return errors.New("failed to unmarshal app_name")
		}
		// Optional: proplets without a cached copy do not send a digest.
		digest, _ := msg["digest"].(string)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		select {
		case containerChan <- proxy.ContainerRequest{Name: appName, Digest: digest}:
			logger.Info("Received container request", slog.String("app_name", appName))

			return nil
		case <-ctx.Done():
			logger.Error("Channel full, request timed out waiting for containerChan slot",
				slog.String("app_name", appName))

			return errors.New("timeout waiting for container channel slot")
		}
	}
}
