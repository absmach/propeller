package proxy_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/mqtt"
	"github.com/absmach/propeller/pkg/proplet"
	"github.com/absmach/propeller/proxy"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

const testRepo = "app"

type fakePubSub struct {
	mqtt.PubSub

	published chan any
}

func (f *fakePubSub) Publish(_ context.Context, _ string, msg any) error {
	f.published <- msg

	return nil
}

// newRegistry serves one single-layer artifact per tag.
func newRegistry(t *testing.T, tags map[string][]byte) string {
	t.Helper()

	content := map[string][]byte{}
	for tag, layer := range tags {
		manifest, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Layers:    []ocispec.Descriptor{{Digest: digest.FromBytes(layer), Size: int64(len(layer))}},
		})
		require.NoError(t, err)
		content["/v2/"+testRepo+"/manifests/"+tag] = manifest
		content["/v2/"+testRepo+"/manifests/"+digest.FromBytes(manifest).String()] = manifest
		content["/v2/"+testRepo+"/blobs/"+digest.FromBytes(layer).String()] = layer
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := content[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)

			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		}
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	original := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = original })

	return strings.TrimPrefix(srv.URL, "https://")
}

//nolint:paralleltest // newRegistry replaces http.DefaultTransport
func TestProxyArtifactRequests(t *testing.T) {
	v1, v2 := []byte("version-one"), []byte("version-two!")
	host := newRegistry(t, map[string][]byte{"latest": v2, "v1": v1})
	v1Digest, v2Digest := digest.FromBytes(v1).String(), digest.FromBytes(v2).String()

	cases := []struct {
		desc        string
		image       string
		held        string
		data        string
		digest      string
		notModified bool
	}{
		{desc: "no cached copy defaults to latest", image: testRepo, data: string(v2), digest: v2Digest},
		{desc: "current copy is not resent", image: testRepo, held: v2Digest, digest: v2Digest, notModified: true},
		{desc: "outdated copy gets the new version", image: testRepo, held: v1Digest, data: string(v2), digest: v2Digest},
		{desc: "requested tag is honoured", image: testRepo + ":v1", data: string(v1), digest: v1Digest},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			ctx := t.Context()
			ps := &fakePubSub{published: make(chan any, 10)}
			svc, err := proxy.NewService(ctx, ps, "tenant", "channel", proxy.HTTPProxyConfig{ChunkSize: 5}, slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			go func() { _ = svc.StreamHTTP(ctx) }()
			go func() { _ = svc.StreamMQTT(ctx) }()

			image := host + "/" + tc.image
			svc.ContainerChan() <- proxy.ContainerRequest{Name: image, Digest: tc.held}

			next := func() any {
				select {
				case msg := <-ps.published:
					return msg
				case <-time.After(5 * time.Second):
					require.FailNow(t, "timed out waiting for proxy reply")

					return nil
				}
			}

			if tc.notModified {
				require.Equal(t, proplet.ArtifactNotModified{AppName: image, Digest: tc.digest, NotModified: true}, next())

				return
			}

			var data []byte
			for {
				chunk, ok := next().(proplet.ChunkPayload)
				require.True(t, ok)
				require.Equal(t, tc.digest, chunk.Digest)
				data = append(data, chunk.Data...)
				if chunk.ChunkIdx == chunk.TotalChunks-1 {
					break
				}
			}
			require.Equal(t, tc.data, string(data))
		})
	}
}
