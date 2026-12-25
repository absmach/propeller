package server

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListenerAddress(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for host, want := range map[string]string{
		"": ":7070", "localhost": "localhost:7070", "127.0.0.1": "127.0.0.1:7070",
		"::1": "[::1]:7070", "[::1]": "[::1]:7070", "fd01::1": "[fd01::1]:7070",
	} {
		cfg := Config{Host: host, Port: "7070"}
		s, ok := NewServer(ctx, cancel, "test", cfg, http.NotFoundHandler(), slog.Default()).(*HTTPServer)
		require.True(t, ok)
		require.Equal(t, want, s.server.Addr)
	}
}
