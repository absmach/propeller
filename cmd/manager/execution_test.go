package main

import (
	"log/slog"
	"testing"

	"github.com/absmach/propeller/pkg/server"
	"github.com/stretchr/testify/require"
)

func TestExecutionRequiresPrivateListenerAndAuthority(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"", "0.0.0.0", "::", "[::]", "[::1]:80", "[2001:db8::1]", "fd01::1", "192.168.5.7", "public.example", "8.8.8.8"} {
		_, err := executionAuthority(t.Context(), &server.Config{Host: host}, "", slog.Default())
		require.ErrorContains(t, err, "loopback")
	}
	for _, cfg := range []server.Config{
		{Host: "127.0.0.1"},
		{Host: "::1"},
		{Host: "[::1]"},
		{Host: "10.0.0.1", CertFile: "cert", KeyFile: "key"},
		{Host: "[fd01::1]", CertFile: "cert", KeyFile: "key"},
	} {
		_, err := executionAuthority(t.Context(), &cfg, "", slog.Default())
		require.ErrorContains(t, err, "authority")
	}
}

func TestExecutionFileRequiresDurableMode(t *testing.T) {
	t.Setenv("MANAGER_DURABLE_EXECUTION", "false")
	_, err := loadSettings(t.Context(), config{ExecutionFile: "runtime.json"})
	require.ErrorContains(t, err, "requires durable execution")
	s, err := loadSettings(t.Context(), config{})
	require.NoError(t, err)
	require.Nil(t, s.authority)
}
