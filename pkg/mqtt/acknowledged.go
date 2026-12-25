package mqtt

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"sync/atomic"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

var errPublisherConfig = errors.New("invalid acknowledged MQTT publisher configuration")

// AcknowledgedPublisher owns one clean QoS 1 connection. The Paho client
// never escapes or reconnects. On reconnect Paho can complete an old token
// while replacing its ID for replay, before receiving a PUBACK.
type AcknowledgedPublisher struct {
	session *pubsub
	closed  atomic.Bool
}

// NewAcknowledgedPublisher opens a TLS connection to a deployment-owned
// broker. Drain and close the publisher before replacing the session.
func NewAcknowledgedPublisher(address, id, username, password string, timeout time.Duration, cfg *TLSConfig) (*AcknowledgedPublisher, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "tls" && u.Scheme != "ssl" && u.Scheme != "mqtts") ||
		u.Hostname() == "" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.Fragment != "" || id == "" || timeout <= 0 || (cfg != nil && cfg.InsecureSkipVerify) {
		return nil, errPublisherConfig
	}
	tlsCfg, err := tlsConfigFrom(cfg)
	if err != nil {
		return nil, errPublisherConfig
	}
	// Dial only this broker. Do not inherit proxy settings from the process.
	open := func(_ *url.URL, _ paho.ClientOptions) (net.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp", u.Host, tlsCfg)
	}

	return connectAcknowledged(address, id, username, password, timeout, open)
}

func connectAcknowledged(address, id, username, password string, timeout time.Duration, open paho.OpenConnectionFunc) (*AcknowledgedPublisher, error) {
	opts := paho.NewClientOptions().
		AddBroker(address).
		SetClientID(id).
		SetUsername(username).
		SetPassword(password).
		SetProtocolVersion(4).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectRetry(false).
		SetStore(paho.NewMemoryStore()).
		SetMaxIncomingPacketSize(4096).
		SetConnectTimeout(timeout).
		SetWriteTimeout(timeout).
		SetCustomOpenConnectionFn(open)
	client := paho.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(timeout) || token.Error() != nil {
		client.Disconnect(0)

		return nil, errors.New("acknowledged MQTT connection failed")
	}

	return &AcknowledgedPublisher{session: &pubsub{client: client, qos: 1, timeout: timeout}}, nil
}

func (p *AcknowledgedPublisher) Publish(ctx context.Context, topic string, msg any) error {
	if p == nil || p.session == nil || p.closed.Load() {
		return ErrNotSubmitted
	}

	return p.session.Publish(ctx, topic, msg)
}

// Close is terminal. No stored packet or message ID crosses into a new client.
func (p *AcknowledgedPublisher) Close() error {
	if p.session != nil && !p.closed.Swap(true) {
		p.session.client.Disconnect(disconnTimeout)
	}

	return nil
}
