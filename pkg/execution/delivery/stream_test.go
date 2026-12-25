package delivery_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/delivery"
	"github.com/absmach/propeller/pkg/mqtt"
	"github.com/stretchr/testify/require"
)

type publisher func(context.Context, string, any) error

func (p publisher) Publish(ctx context.Context, topic string, msg any) error {
	return p(ctx, topic, msg)
}

func TestFirstHopOnly(t *testing.T) {
	t.Parallel()
	db, cfg := database(t), config()
	ctx := t.Context()
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	accept := func(e actions.Effect, raw []byte) {
		_, err := store.Accept(ctx, execution.Input{
			Tenant: e.Tenant, Source: e.Source, EventID: e.EventID, Actor: e.Actor,
			TraceID: e.TraceID, EventTime: time.Now(), Payload: raw,
		}, nil)
		require.NoError(t, err)
	}
	e := effect(cfg)
	accept(e, []byte(`{"value":97,"origin":"forged","traceId":"untrusted"}`))
	var output []byte
	var calls int
	p := publisher(func(ctx context.Context, topic string, msg any) error {
		calls++
		require.Equal(t, "m/"+e.Tenant+"/c/target/outputs/"+cfg.Name, topic)
		_, ok := ctx.Deadline()
		require.True(t, ok)
		if calls > 1 {
			return errors.New("simulated missing broker acknowledgement")
		}
		// Match the JSON encoder used by pkg/mqtt.
		data, err := json.Marshal(msg)
		require.NoError(t, err)
		output = data

		return nil
	})
	_, err = delivery.NewStream(db, cfg, "target/../control", p)
	require.ErrorIs(t, err, delivery.ErrConfig)
	self, err := delivery.NewStream(db, cfg, e.Source.Channel, p)
	require.NoError(t, err)
	require.Equal(t, execution.Refused, self.Send(ctx, e))
	stream, err := delivery.NewStream(db, cfg, "target", p)
	require.NoError(t, err)
	require.Equal(t, execution.Confirmed, stream.Send(ctx, e))
	require.Equal(t, execution.Confirmed, stream.Send(ctx, retry(e)))
	require.Equal(t, execution.Confirmed, stream.Lookup(ctx, e))
	var wire struct {
		ID     string `json:"deliveryId"`
		Trace  string `json:"traceId"`
		Hops   int    `json:"hops"`
		Origin struct {
			Tenant, Actor, EventID string
			Source                 execution.Source
		} `json:"propellerOrigin"`
		Fields map[string]string `json:"fields"`
	}
	require.NoError(t, json.Unmarshal(output, &wire))
	require.Equal(t, e.Key, wire.ID)
	require.Equal(t, e.TraceID, wire.Trace)
	require.Equal(t, 1, wire.Hops)
	require.Equal(t, e.Actor, wire.Origin.Actor)
	require.Equal(t, e.EventID, wire.Origin.EventID)
	require.Equal(t, e.Tenant, wire.Origin.Tenant)
	require.Equal(t, e.Source, wire.Origin.Source)
	require.Equal(t, map[string]string{"window": "private-window"}, wire.Fields)
	for _, raw := range [][]byte{output, []byte(`{"hops":0}`), []byte(`{"propellerOrigin":null}`)} {
		relayed := effect(cfg)
		accept(relayed, raw)
		require.Equal(t, execution.Refused, stream.Send(ctx, relayed))
	}
	require.Equal(t, 1, calls)
	lost := effect(cfg)
	accept(lost, []byte(`{"value":98}`))
	require.Equal(t, execution.Unknown, stream.Send(ctx, lost))
	require.Equal(t, execution.Unknown, stream.Lookup(ctx, lost))
	require.Equal(t, execution.Unknown, stream.Send(ctx, retry(lost)))
	require.Equal(t, 2, calls)
}

func TestStreamUnsubmittedRetry(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	_, err = store.Accept(ctx, execution.Input{
		Tenant: e.Tenant, Source: e.Source, EventID: e.EventID, Actor: e.Actor,
		TraceID: e.TraceID, EventTime: time.Now(), Payload: []byte(`{"value":97}`),
	}, nil)
	require.NoError(t, err)

	var calls int
	p := publisher(func(context.Context, string, any) error {
		calls++
		if calls == 1 {
			return errors.Join(mqtt.ErrNotSubmitted, context.DeadlineExceeded)
		}

		return nil
	})
	stream, err := delivery.NewStream(db, cfg, "target", p)
	require.NoError(t, err)
	require.Equal(t, execution.NotSent, stream.Send(ctx, e))
	require.Equal(t, execution.NotSent, stream.Lookup(ctx, e))
	require.Equal(t, execution.Confirmed, stream.Send(ctx, retry(e)))
	require.Equal(t, execution.Confirmed, stream.Send(ctx, retry(e)))
	require.Equal(t, 2, calls)
}

func TestStreamRefusalEvidence(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	_, err = store.Accept(ctx, execution.Input{
		Tenant: e.Tenant, Source: e.Source, EventID: e.EventID, Actor: e.Actor,
		TraceID: e.TraceID, EventTime: time.Now(), Payload: []byte(`{"value":97}`),
	}, nil)
	require.NoError(t, err)

	var checks, published int
	cfg.Authorize = func(_ context.Context, access delivery.Access) error {
		if access.Operation == delivery.Publish {
			checks++
			if checks == 2 { // authorization revoked after reservation
				return delivery.ErrDenied
			}
		}

		return nil
	}
	p := publisher(func(context.Context, string, any) error {
		published++

		return nil
	})
	stream, err := delivery.NewStream(db, cfg, "target", p)
	require.NoError(t, err)
	require.Equal(t, execution.Refused, stream.Send(ctx, e))

	// Restart after the refusal was persisted but before FinishAction.
	again, err := delivery.NewStream(db, cfg, "target", p)
	require.NoError(t, err)
	require.Equal(t, execution.Unknown, again.Lookup(ctx, retry(e)))
	require.Equal(t, execution.NotSent, again.Lookup(ctx, e))
	require.Zero(t, published)
	require.Equal(t, execution.Confirmed, again.Send(ctx, retry(e)))
	require.Equal(t, 1, published)
}

// The ordinary Manager/Proxy client can replace tokens on reconnect. Reject it
// even if it is configured with an acknowledged QoS.
func TestStreamRejectsOrdinaryPubSub(t *testing.T) {
	t.Parallel()
	var client struct{ mqtt.PubSub }
	_, err := delivery.NewStream(database(t), config(), "target", client)
	require.ErrorIs(t, err, delivery.ErrConfig)
}
