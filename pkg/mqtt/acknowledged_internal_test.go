package mqtt

import (
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/stretchr/testify/require"
)

func TestAcknowledgedPublisherSession(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"mid-write", "before-puback", "acknowledged"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			var opened atomic.Int32
			conn, broker := net.Pipe()
			defer broker.Close()
			require.NoError(t, broker.SetDeadline(time.Now().Add(5*time.Second)))
			open := func(_ *url.URL, _ paho.ClientOptions) (net.Conn, error) {
				if opened.Add(1) > 1 {
					return nil, net.ErrClosed
				}

				return conn, nil
			}
			var p *AcknowledgedPublisher
			connected := make(chan error, 1)
			go func() {
				var err error
				p, err = connectAcknowledged("tls://broker.invalid:8883", "demo", "user", "secret", 3*time.Second, open)
				connected <- err
			}()
			packet, err := packets.ReadPacket(broker)
			require.NoError(t, err)
			connect, ok := packet.(*packets.ConnectPacket)
			require.True(t, ok)
			require.True(t, connect.CleanSession)
			require.NoError(t, packets.NewControlPacket(packets.Connack).Write(broker))
			require.NoError(t, <-connected)
			defer p.Close()
			opts := p.session.client.OptionsReader()
			require.False(t, opts.AutoReconnect())
			require.False(t, opts.ConnectRetry())

			result := make(chan error, 1)
			go func() { result <- p.Publish(t.Context(), "reports", true) }()
			if phase == "mid-write" {
				// Drop the connection before a complete publication reaches the broker.
				_, err := io.ReadFull(broker, make([]byte, 1))
				require.NoError(t, err)
			} else {
				packet, err := packets.ReadPacket(broker)
				require.NoError(t, err)
				pub, ok := packet.(*packets.PublishPacket)
				require.True(t, ok)
				require.Equal(t, byte(1), pub.Qos)
				require.False(t, pub.Dup)
				require.NotZero(t, pub.MessageID)
				if phase == "acknowledged" {
					ack := &packets.PubackPacket{MessageType: packets.Puback, MessageID: pub.MessageID}
					require.NoError(t, ack.Write(broker))
					require.NoError(t, <-result)
				}
			}
			require.NoError(t, broker.Close())
			if phase != "acknowledged" {
				err := <-result
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrNotSubmitted)
			}
			require.Eventually(t, func() bool { return !p.session.client.IsConnected() }, time.Second, time.Millisecond)
			require.ErrorIs(t, p.Publish(t.Context(), "reports", true), ErrNotSubmitted)
			require.NoError(t, p.Close())
			require.ErrorIs(t, p.Publish(t.Context(), "reports", true), ErrNotSubmitted)
			require.Equal(t, int32(1), opened.Load())
		})
	}
}

func TestAcknowledgedPublisherRequiresTLS(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"tcp://broker.invalid:1883", "tls://user@broker.invalid:8883", "tls://broker.invalid", "tls://broker.invalid:8883/route"} {
		_, err := NewAcknowledgedPublisher(address, "id", "user", "secret", time.Second, nil)
		require.ErrorIs(t, err, errPublisherConfig)
	}
	_, err := NewAcknowledgedPublisher("tls://broker.invalid:8883", "id", "user", "secret", time.Second, &TLSConfig{InsecureSkipVerify: true})
	require.ErrorIs(t, err, errPublisherConfig)
}
