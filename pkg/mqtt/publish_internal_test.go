package mqtt

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/require"
)

type publishClient struct {
	paho.Client

	enqueue func() paho.Token
}

func (c publishClient) Publish(_ string, _ byte, _ bool, _ any) paho.Token {
	return c.enqueue()
}

type publishToken struct {
	paho.Token

	done chan struct{}
	err  error
}

func (t *publishToken) Done() <-chan struct{} { return t.done }
func (t *publishToken) Error() error          { return t.err }

func TestPublishCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		lost := errors.New("connection lost while awaiting PUBACK")
		for _, want := range []error{nil, lost} {
			token := &publishToken{done: make(chan struct{})}
			client := publishClient{enqueue: func() paho.Token { return token }}
			ps := &pubsub{client: client, qos: 1, timeout: time.Second}
			result := make(chan error, 1)
			go func() { result <- ps.Publish(t.Context(), "test", true) }()
			synctest.Wait()
			require.Empty(t, result)
			token.err = want
			close(token.done)
			require.ErrorIs(t, <-result, want)
		}
	})
}

func TestPublishDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := publishClient{enqueue: func() paho.Token {
			time.Sleep(40 * time.Millisecond)

			return &publishToken{done: make(chan struct{})}
		}}
		ps := &pubsub{client: client, qos: 1, timeout: 400 * time.Millisecond}
		for _, tc := range []struct {
			deadline, elapsed time.Duration
			want              error
		}{
			{10 * time.Millisecond, 10 * time.Millisecond, context.DeadlineExceeded},   // enqueue
			{100 * time.Millisecond, 100 * time.Millisecond, context.DeadlineExceeded}, // ACK
			{time.Second, ps.timeout, errPublishTimeout},                               // one shared transport budget
		} {
			ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
			start := time.Now()
			err := ps.Publish(ctx, "test", true)
			cancel()
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.elapsed, time.Since(start))
		}
	})
}

type slowMessage struct{}

func (slowMessage) MarshalJSON() ([]byte, error) {
	time.Sleep(2 * time.Millisecond)

	return []byte("true"), nil
}

func TestPublishDeadlineDuringEncoding(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := publishClient{enqueue: func() paho.Token {
			calls.Add(1)

			return &publishToken{done: make(chan struct{})}
		}}
		ps := &pubsub{client: client, qos: 1, timeout: time.Second}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		err := ps.Publish(ctx, "test", slowMessage{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, ErrNotSubmitted)
		require.ErrorIs(t, ps.Publish(t.Context(), "test", make(chan int)), ErrNotSubmitted)
		synctest.Wait()
		require.Zero(t, calls.Load())
	})
}

func TestPublishCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		client := publishClient{enqueue: func() paho.Token {
			if calls.Add(1) == 1 {
				<-release
			}

			return &publishToken{done: make(chan struct{})}
		}}
		ps := &pubsub{client: client, qos: 1, timeout: time.Minute}
		canceled, stop := context.WithCancel(t.Context())
		stop()
		err := ps.Publish(canceled, "test", true)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, ErrNotSubmitted)
		require.Zero(t, calls.Load())

		// Cancel first during enqueue, then while waiting for PUBACK.
		for range 2 {
			ctx, cancel := context.WithCancelCause(t.Context())
			result := make(chan error, 1)
			start := time.Now()
			go func() { result <- ps.Publish(ctx, "test", true) }()
			synctest.Wait()
			cancel(ErrNotSubmitted)
			err := <-result
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, ErrNotSubmitted)
			require.Equal(t, time.Duration(0), time.Since(start))
		}
		close(release)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load())
	})
}

func TestPublishDisconnected(t *testing.T) {
	t.Parallel()
	ps := &pubsub{client: paho.NewClient(paho.NewClientOptions()), qos: 1, timeout: time.Second}
	err := ps.Publish(t.Context(), "test", true)
	require.ErrorIs(t, err, ErrNotSubmitted)
	require.ErrorIs(t, err, paho.ErrNotConnected)
}

func TestPublishBoundsStalledEnqueues(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		token := &publishToken{done: make(chan struct{})}
		close(token.done)
		client := publishClient{enqueue: func() paho.Token {
			calls.Add(1)
			<-release

			return token
		}}
		ps := &pubsub{client: client, qos: 1, timeout: time.Second}
		for i := range 2 * maxConcurrentEnqueues {
			err := ps.Publish(t.Context(), "test", true)
			require.ErrorIs(t, err, errPublishTimeout)
			require.Equal(t, i >= maxConcurrentEnqueues, errors.Is(err, ErrNotSubmitted))
		}
		synctest.Wait()
		require.Equal(t, int32(maxConcurrentEnqueues), calls.Load())
		close(release)
		synctest.Wait()
		// Expired callers must not publish after capacity returns.
		require.Equal(t, int32(maxConcurrentEnqueues), calls.Load())
		require.NoError(t, ps.Publish(t.Context(), "test", true))
		require.Equal(t, int32(maxConcurrentEnqueues+1), calls.Load())
	})
}
