package mqtt

import (
	"errors"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/require"
)

type publishClient struct {
	paho.Client

	token *publishToken
}

func (c publishClient) Publish(_ string, _ byte, _ bool, _ any) paho.Token {
	return c.token
}

type publishToken struct {
	paho.Token

	complete   bool
	final, err error
}

func (t *publishToken) WaitTimeout(time.Duration) bool {
	t.err = t.final

	return t.complete
}

func (t *publishToken) Error() error { return t.err }

func TestPublishCompletion(t *testing.T) {
	t.Parallel()
	lost := errors.New("connection lost while awaiting PUBACK")
	for _, tc := range []struct {
		token *publishToken
		want  error
	}{
		{&publishToken{err: lost}, lost},
		{&publishToken{complete: true, final: lost}, lost},
		{&publishToken{complete: true}, nil},
		{&publishToken{}, errPublishTimeout},
	} {
		ps := &pubsub{client: publishClient{token: tc.token}, qos: 1, timeout: time.Second}
		require.ErrorIs(t, ps.Publish(t.Context(), "test", true), tc.want)
	}
}
