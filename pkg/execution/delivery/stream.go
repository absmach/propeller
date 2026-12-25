package delivery

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/mqtt"
)

// Publisher returns nil only for a broker acknowledgement of this publish.
// Use mqtt.NewAcknowledgedPublisher or a trusted equivalent. Only wrap
// mqtt.ErrNotSubmitted when an enqueue is known to have been refused.
type Publisher interface {
	Publish(ctx context.Context, topic string, msg any) error
}

type Stream struct {
	binding

	channel, topic string
	publisher      Publisher
}

func NewStream(db *sql.DB, cfg Config, channel string, publisher Publisher) (*Stream, error) {
	b, err := bind(db, cfg)
	// Ordinary PubSub clients can replay and replace tokens across reconnect.
	// Their successful completion is insufficient evidence for the ledger.
	_, ordinary := publisher.(mqtt.PubSub)
	if err != nil || publisher == nil || ordinary || !identifier.MatchString(channel) {
		return nil, ErrConfig
	}

	return &Stream{binding: b, channel: channel, topic: "m/" + cfg.Tenant + "/c/" + channel + "/outputs/" + cfg.Name, publisher: publisher}, nil
}

type origin struct {
	Tenant  string           `json:"tenant"`
	Source  execution.Source `json:"source"`
	EventID string           `json:"eventId"`
	Actor   string           `json:"actor"`
}

type publication struct {
	ID      string                    `json:"deliveryId"`
	Origin  origin                    `json:"propellerOrigin"`
	TraceID string                    `json:"traceId"`
	Hops    int                       `json:"hops"`
	Fields  map[string]jsontext.Value `json:"fields"`
}

func (s *Stream) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if !s.valid(e) || e.Source.Channel == s.channel {
		return execution.Refused
	}
	if err := s.original(ctx, e); err != nil {
		return before(err)
	}
	digest, err := s.digest(e, s.topic)
	if err != nil {
		return before(err)
	}
	msg := publication{
		ID: e.Key, Origin: origin{Tenant: e.Tenant, Source: e.Source, EventID: e.EventID, Actor: e.Actor},
		TraceID: e.TraceID, Hops: 1, Fields: e.Fields,
	}
	access := s.access(Publish, e)

	return s.dispatch(ctx, e, digest, access, func(ctx context.Context) result {
		if err := s.publisher.Publish(ctx, s.topic, msg); err != nil {
			if errors.Is(err, mqtt.ErrNotSubmitted) {
				return result{outcome: execution.NotSent}
			}

			return result{outcome: execution.Unknown}
		}

		return result{outcome: execution.Confirmed, receipt: e.Key}
	})
}

func (s *Stream) Lookup(ctx context.Context, e actions.Effect) execution.Delivery {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if !s.valid(e) || s.check(ctx, s.access(Inspect, e)) != nil {
		return execution.Unknown
	}
	digest, err := s.digest(e, s.topic)
	if err != nil {
		return execution.Unknown
	}
	status, ok := s.recorded(ctx, e, digest)
	if !ok {
		return execution.Unknown
	}
	if status == execution.Refused {
		return execution.NotSent
	}

	return status
}

// Only first-hop publishing is supported. In addition to the dedicated
// outputs namespace, check the original receipt before template projection
// can strip the marker from a relayed message.
func (s *Stream) original(ctx context.Context, e actions.Effect) error {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM execution_receipts
		WHERE tenant=$1 AND source_type=$2 AND binding=$3 AND channel=$4 AND event_id=$5 AND actor=$6 AND trace_id=$7`,
		e.Tenant, e.Source.Type, e.Source.Binding, e.Source.Channel, e.EventID, e.Actor, e.TraceID).Scan(&raw)
	if err != nil {
		return ErrUnavailable
	}
	var event map[string]jsontext.Value
	if len(raw) > execution.MaxEventBytes || json.Unmarshal(raw, &event) != nil || event == nil ||
		event["propellerOrigin"] != nil || event["hops"] != nil {
		return ErrDenied
	}

	return nil
}
