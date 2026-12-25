package mqtt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type TLSConfig struct {
	CAPath             string
	CertPath           string
	KeyPath            string
	InsecureSkipVerify bool
}

type lwtMessage struct {
	Status    string `json:"status"`
	PropletID string `json:"proplet_id"`
}

const (
	connTimeout    = 10
	reconnTimeout  = 1
	disconnTimeout = 250

	maxConcurrentEnqueues = 64

	subscribeMaxRetries = 10
	subscribeRetryDelay = 3 * time.Second
)

var (
	// ErrNotSubmitted means the message was neither queued nor sent. Only
	// return it when it is safe to submit the same publication again.
	ErrNotSubmitted = errors.New("MQTT publication not submitted")

	errPublishTimeout     = errors.New("failed to publish due to timeout reached")
	errSubscribeTimeout   = errors.New("failed to subscribe due to timeout reached")
	errUnsubscribeTimeout = errors.New("failed to unsubscribe due to timeout reached")
	errEmptyTopic         = errors.New("empty topic")
	errEmptyID            = errors.New("empty ID")

	aliveTopicTemplate = "m/%s/c/%s/control/proplet/alive"
)

type pubsub struct {
	client  mqtt.Client
	qos     byte
	timeout time.Duration
	logger  *slog.Logger

	enqueueOnce  sync.Once
	enqueueSlots chan struct{}
}

type Handler func(topic string, msg map[string]any) error

type PubSub interface {
	Publish(ctx context.Context, topic string, msg any) error
	Subscribe(ctx context.Context, topic string, handler Handler) error
	Unsubscribe(ctx context.Context, topic string) error
	Disconnect(ctx context.Context) error
}

func NewPubSub(url string, qos byte, id, username, password, tenantID, channelID string, timeout time.Duration, logger *slog.Logger, tlsCfg *TLSConfig) (PubSub, error) {
	if id == "" {
		return nil, errEmptyID
	}

	client, err := newClient(url, id, username, password, tenantID, channelID, timeout, logger, tlsCfg)
	if err != nil {
		return nil, err
	}

	return &pubsub{
		client:  client,
		qos:     qos,
		timeout: timeout,
		logger:  logger,
	}, nil
}

// Publish shares one deadline across slot acquisition, enqueue and completion.
// Cancellation cannot retract a message already submitted to Paho.
func (ps *pubsub) Publish(ctx context.Context, topic string, msg any) error {
	if topic == "" {
		return errEmptyTopic
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrNotSubmitted, err)
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return errors.Join(ErrNotSubmitted, err)
	}

	ctx, cancel := context.WithTimeoutCause(ctx, ps.timeout, errPublishTimeout)
	defer cancel()
	token, err := ps.enqueue(ctx, topic, data)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return publishCancellation(ctx)
	case <-token.Done():
		// Completion also signals asynchronous failures while awaiting PUBACK.
		err := token.Error()
		// Paho refuses a disconnected client before allocating a packet ID
		// or persisting the publication for a subsequent reconnect.
		if errors.Is(err, mqtt.ErrNotConnected) {
			return errors.Join(ErrNotSubmitted, err)
		}

		return err
	}
}

func publishCancellation(ctx context.Context) error {
	// A caller-provided cancellation cause cannot prove non-submission.
	if errors.Is(context.Cause(ctx), errPublishTimeout) {
		return errPublishTimeout
	}

	return ctx.Err()
}

func (ps *pubsub) Subscribe(ctx context.Context, topic string, handler Handler) error {
	if topic == "" {
		return errEmptyTopic
	}

	var subscribeErr error
	for attempt := range subscribeMaxRetries {
		token := ps.client.Subscribe(topic, ps.qos, ps.mqttHandler(handler))
		if ok := token.WaitTimeout(ps.timeout); !ok {
			subscribeErr = errSubscribeTimeout
		} else {
			subscribeErr = token.Error()
		}

		if subscribeErr == nil {
			return nil
		}

		if attempt == subscribeMaxRetries-1 {
			break
		}

		if ps.logger != nil {
			ps.logger.Warn(
				"failed to subscribe to topic, retrying",
				slog.String("topic", topic),
				slog.Int("attempt", attempt+1),
				slog.Int("max_retries", subscribeMaxRetries),
				slog.String("error", subscribeErr.Error()),
			)
		}

		timer := time.NewTimer(subscribeRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}

	return subscribeErr
}

func (ps *pubsub) Unsubscribe(ctx context.Context, topic string) error {
	if topic == "" {
		return errEmptyTopic
	}

	token := ps.client.Unsubscribe(topic)
	if token.Error() != nil {
		return token.Error()
	}

	if ok := token.WaitTimeout(ps.timeout); !ok {
		return errUnsubscribeTimeout
	}

	return nil
}

func (ps *pubsub) Disconnect(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		ps.client.Disconnect(disconnTimeout)

		return nil
	}
}

// Paho can block inside Publish before returning a token and has no context
// parameter. Acquire capacity before spawning and retain it until Paho returns,
// even when the caller stops waiting. ACK waits do not occupy enqueue slots.
func (ps *pubsub) enqueue(ctx context.Context, topic string, data []byte) (mqtt.Token, error) {
	if ctx.Err() != nil {
		return nil, errors.Join(ErrNotSubmitted, publishCancellation(ctx))
	}
	ps.enqueueOnce.Do(func() { ps.enqueueSlots = make(chan struct{}, maxConcurrentEnqueues) })
	select {
	case <-ctx.Done():
		return nil, errors.Join(ErrNotSubmitted, publishCancellation(ctx))
	case ps.enqueueSlots <- struct{}{}:
	}
	// Cancellation and the publisher compete for a single decision. If
	// cancellation wins, even a late goroutine cannot submit the packet.
	var claimed atomic.Bool
	result := make(chan mqtt.Token, 1)
	go func() {
		defer func() { <-ps.enqueueSlots }()
		if ctx.Err() == nil && !claimed.Swap(true) {
			result <- ps.client.Publish(topic, ps.qos, false, data)
		}
	}()

	select {
	case <-ctx.Done():
		if !claimed.Swap(true) {
			return nil, errors.Join(ErrNotSubmitted, publishCancellation(ctx))
		}

		return nil, publishCancellation(ctx)
	case token := <-result:
		return token, nil
	}
}

func tlsConfigFrom(cfg *TLSConfig) (*tls.Config, error) {
	if cfg == nil {
		return nil, nil //nolint:nilnil
	}

	tlsCfg := &tls.Config{
		InsecureSkipVerify: cfg.InsecureSkipVerify,
	}

	if cfg.CAPath != "" {
		caCert, err := os.ReadFile(cfg.CAPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read CA certificate '%s': %w", cfg.CAPath, err)
		}

		caPool := x509.NewCertPool()
		if !caPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA certificate from '%s'", cfg.CAPath)
		}

		tlsCfg.RootCAs = caPool
	}

	if cfg.CertPath != "" && cfg.KeyPath != "" {
		clientCert, err := tls.LoadX509KeyPair(cfg.CertPath, cfg.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate: %w", err)
		}

		tlsCfg.Certificates = []tls.Certificate{clientCert}
	} else if cfg.CertPath != "" || cfg.KeyPath != "" {
		return nil, errors.New("both CertPath and KeyPath must be provided for mutual TLS")
	}

	return tlsCfg, nil
}

func newClient(address, id, username, password, tenantID, channelID string, timeout time.Duration, logger *slog.Logger, tlsCfg *TLSConfig) (mqtt.Client, error) {
	opts := mqtt.NewClientOptions().
		AddBroker(address).
		SetClientID(id).
		SetUsername(username).
		SetPassword(password).
		SetCleanSession(true).
		SetAutoReconnect(true).
		SetConnectTimeout(connTimeout * time.Second).
		SetMaxReconnectInterval(reconnTimeout * time.Minute)

	tlsConfig, err := tlsConfigFrom(tlsCfg)
	if err != nil {
		return nil, err
	}

	if tlsConfig != nil {
		opts.SetTLSConfig(tlsConfig)

		if logger != nil {
			if tlsCfg.InsecureSkipVerify {
				logger.Warn("TLS certificate verification disabled — do not use in production",
					slog.Bool("insecure_skip_verify", true),
				)
			}
			logger.Info("TLS configured for MQTT connection",
				slog.Bool("insecure_skip_verify", tlsCfg.InsecureSkipVerify),
				slog.Bool("custom_ca", tlsCfg.CAPath != ""),
				slog.Bool("client_cert", tlsCfg.CertPath != ""),
			)
		}
	}

	if channelID != "" {
		topic := fmt.Sprintf(aliveTopicTemplate, tenantID, channelID)
		lwtPayload, err := json.Marshal(lwtMessage{Status: "offline", PropletID: id})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal LWT payload: %w", err)
		}
		opts.SetWill(topic, string(lwtPayload), 0, false)
	}

	opts.SetOnConnectHandler(func(_ mqtt.Client) {
		logger.Info("MQTT connection established")
	})

	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		args := []any{}
		if err != nil {
			args = append(args, slog.Any("error", err))
		}

		logger.Info("MQTT connection lost", args...)
	})

	opts.SetReconnectingHandler(func(_ mqtt.Client, options *mqtt.ClientOptions) {
		args := []any{}
		if options != nil {
			args = append(args,
				slog.String("entity_id", options.ClientID),
				slog.String("username", options.Username),
			)
		}

		logger.Info("MQTT reconnecting", args...)
	})

	client := mqtt.NewClient(opts)

	token := client.Connect()
	if token.Error() != nil {
		return nil, errors.Join(errors.New("failed to connect to MQTT broker"), token.Error())
	}

	if ok := token.WaitTimeout(timeout); !ok {
		return nil, errors.New("timeout reached while connecting to MQTT broker")
	}

	return client, nil
}

func (ps *pubsub) mqttHandler(h Handler) mqtt.MessageHandler {
	return func(_ mqtt.Client, m mqtt.Message) {
		var msg map[string]any
		if err := json.Unmarshal(m.Payload(), &msg); err != nil {
			ps.logger.Warn(fmt.Sprintf("Failed to unmarshal received message: %s", err))
			// Ack malformed messages; redelivery cannot fix a bad payload.
			m.Ack()

			return
		}

		if err := h(m.Topic(), msg); err != nil {
			ps.logger.Warn(fmt.Sprintf("Failed to handle MQTT message: %s", err))
			// Do not ack on handler error so the broker can redeliver for transient failures.
			return
		}

		m.Ack()
	}
}
