package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	pkgmqtt "github.com/absmach/propeller/pkg/mqtt"
	"github.com/absmach/propeller/pkg/proplet"
)

const (
	chunkBuffer       = 10
	containerChanSize = 100

	PubTopic = "m/%s/c/%s/registry/server"
	SubTopic = "m/%s/c/%s/registry/proplet"

	maxConcurrentFetches = 50
)

// ContainerRequest asks for an artifact. Digest is the version the requester
// already holds, or empty if it holds none.
type ContainerRequest struct {
	Name   string
	Digest string
}

type ProxyService struct {
	orasconfig    HTTPProxyConfig
	pubsub        pkgmqtt.PubSub
	tenantID      string
	channelID     string
	logger        *slog.Logger
	containerChan chan ContainerRequest
	dataChan      chan proplet.ChunkPayload
	mu            sync.Mutex
	fetching      map[ContainerRequest]bool
	activeFetches int
}

func NewService(ctx context.Context, pubsub pkgmqtt.PubSub, tenantID, channelID string, httpCfg HTTPProxyConfig, logger *slog.Logger) (*ProxyService, error) {
	return &ProxyService{
		orasconfig:    httpCfg,
		pubsub:        pubsub,
		tenantID:      tenantID,
		channelID:     channelID,
		logger:        logger,
		containerChan: make(chan ContainerRequest, containerChanSize),
		dataChan:      make(chan proplet.ChunkPayload, chunkBuffer),
		fetching:      make(map[ContainerRequest]bool),
	}, nil
}

func (s *ProxyService) ContainerChan() chan ContainerRequest {
	return s.containerChan
}

func (s *ProxyService) StreamHTTP(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case req := <-s.containerChan:
			s.mu.Lock()
			if s.activeFetches >= maxConcurrentFetches {
				s.mu.Unlock()
				s.logger.Error("maximum concurrent fetches reached, dropping container request",
					slog.String("container", req.Name),
					slog.Int("max_concurrent", maxConcurrentFetches))

				continue
			}
			// Requests holding different digests are distinct: one may only
			// need a not-modified reply while the other needs the chunks.
			if s.fetching[req] {
				s.mu.Unlock()
				s.logger.Debug("already fetching container, skipping duplicate request",
					slog.String("container", req.Name))

				continue
			}
			s.activeFetches++
			s.fetching[req] = true
			s.mu.Unlock()

			go s.serveRequest(ctx, req)
		}
	}
}

func (s *ProxyService) StreamMQTT(ctx context.Context) error {
	containerChunks := make(map[string]int)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case chunk := <-s.dataChan:
			if err := s.pubsub.Publish(ctx, fmt.Sprintf(PubTopic, s.tenantID, s.channelID), chunk); err != nil {
				s.logger.Error("failed to publish container chunk",
					slog.Any("error", err),
					slog.Int("chunk", chunk.ChunkIdx),
					slog.Int("total", chunk.TotalChunks))

				continue
			}

			containerChunks[chunk.AppName]++

			if containerChunks[chunk.AppName] == chunk.TotalChunks {
				s.logger.Info("successfully sent all chunks",
					slog.String("container", chunk.AppName),
					slog.Int("total_chunks", chunk.TotalChunks))
				delete(containerChunks, chunk.AppName)
			}
		}
	}
}

func (s *ProxyService) serveRequest(ctx context.Context, req ContainerRequest) {
	// Released before the final message is sent, so that a request arriving
	// after requesters have seen it starts a new fetch instead of being dropped.
	release := sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.fetching, req)
		s.activeFetches--
	})
	defer release()

	s.logger.Info("fetching container from registry",
		slog.String("container", req.Name))

	chunks, digest, err := s.orasconfig.FetchFromReg(ctx, req.Name, req.Digest, s.orasconfig.ChunkSize)
	if err != nil {
		s.logger.Error("failed to fetch container",
			slog.String("container", req.Name),
			slog.Any("error", err))

		return
	}

	if len(chunks) == 0 {
		release()

		msg := proplet.ArtifactNotModified{AppName: req.Name, Digest: digest, NotModified: true}
		if err := s.pubsub.Publish(ctx, fmt.Sprintf(PubTopic, s.tenantID, s.channelID), msg); err != nil {
			s.logger.Error("failed to publish not-modified reply",
				slog.String("container", req.Name),
				slog.Any("error", err))

			return
		}
		s.logger.Info("container not modified, skipped download",
			slog.String("container", req.Name),
			slog.String("digest", digest))

		return
	}

	s.logger.Info("successfully fetched container, sending chunks",
		slog.String("container", req.Name),
		slog.Int("total_chunks", len(chunks)))

	for i, chunk := range chunks {
		if i == len(chunks)-1 {
			release()
		}
		select {
		case s.dataChan <- chunk:
			s.logger.Debug("sent container chunk to MQTT stream",
				slog.String("container", req.Name),
				slog.Int("chunk", chunk.ChunkIdx),
				slog.Int("total", chunk.TotalChunks))
		case <-ctx.Done():
			return
		}
	}
}
