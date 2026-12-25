package execution

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/cron"
)

type MissedPolicy string

const (
	Skip           MissedPolicy = "skip"
	CatchUpOnce    MissedPolicy = "once"
	BoundedCatchUp MissedPolicy = "bounded"
	MaxCatchUp                  = 16
)

// Schedule binds one approved source ID to a trigger. Actor identifies the
// originator. Principal must be the reviewed RunAs, never a Manager identity.
type Schedule struct {
	Key

	ID               string
	Revision         int64
	Actor, Principal string
	Zone, Cron       string
	Policy           MissedPolicy
	CatchUpLimit     int
	Window           time.Duration // elapsed lookback, zero omits window fields
}

type ScheduleBlock string

const (
	ScheduleInvalid ScheduleBlock = "invalid_schedule"
	ScheduleRetired ScheduleBlock = "retired"
)

type ScheduleStatus struct {
	Schedule

	Generation    int64     // changes on edits, not ticks
	NextDue       time.Time // intended occurrence, preserved across authorization retries
	RetryAt       time.Time // zero unless a provider check is deferred
	BlockedReason ScheduleBlock
	BlockedAt     time.Time // zero while eligible
}

type ScheduleOperation string

const (
	ConfigureSchedule ScheduleOperation = "configure"
	PollSchedules     ScheduleOperation = "poll"
	InvokeSchedule    ScheduleOperation = "invoke"
	InspectSchedule   ScheduleOperation = "inspect"
)

type ScheduleAccess struct {
	Operation  ScheduleOperation
	Schedule   Schedule
	IntendedAt time.Time // only for InvokeSchedule
}

// ScheduleAuthorizer authenticates ctx and checks tenant scope for every
// operation. Poll grants access to the tenant's due list only. Invoke must
// check current rights for the configured actor, principal and exact binding.
// Return ErrUnapproved for definitive denial, another error for an outage.
type ScheduleAuthorizer interface {
	AuthorizeSchedule(ctx context.Context, access ScheduleAccess) error
}

type Scheduler struct {
	store *PostgresStore
	auth  ScheduleAuthorizer
}

func NewScheduler(db *sql.DB, auth ScheduleAuthorizer) (*Scheduler, error) {
	if auth == nil {
		return nil, ErrUnapproved
	}
	store, err := NewPostgresStore(db)
	if err != nil {
		return nil, err
	}

	return &Scheduler{store: store, auth: auth}, nil
}

type recurrence struct {
	cron.Schedule

	zone *time.Location
}

// Allow IANA names and links such as Etc/GMT+5 and US/Eastern, but
// never filesystem aliases to a Manager's own zone or auxiliary tz trees.
var zoneName = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)

func stableZone(name string) bool {
	if len(name) > 255 || !zoneName.MatchString(name) {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		switch strings.ToLower(component) {
		case "local", "localtime", "posixrules", "posix", "right":
			return false
		}
	}

	return true
}

func (s Schedule) parse() (recurrence, error) {
	if !identifier.MatchString(s.Tenant) || !identifier.MatchString(s.TriggerID) ||
		!identifier.MatchString(s.ID) || !identifier.MatchString(s.Principal) ||
		!witName.MatchString(s.Actor) || s.Revision < 1 ||
		s.Window < 0 || s.Window%time.Second != 0 ||
		!stableZone(s.Zone) ||
		len(s.Cron) > 256 || strings.Contains(s.Cron, "=") || len(strings.Fields(s.Cron)) != 5 {
		return recurrence{}, ErrInvalid
	}
	switch s.Policy {
	case Skip, CatchUpOnce:
		if s.CatchUpLimit != 0 {
			return recurrence{}, ErrInvalid
		}
	case BoundedCatchUp:
		if s.CatchUpLimit < 1 || s.CatchUpLimit > MaxCatchUp {
			return recurrence{}, ErrInvalid
		}
	default:
		return recurrence{}, ErrInvalid
	}
	zone, err := time.LoadLocation(s.Zone)
	if err != nil {
		return recurrence{}, ErrInvalid
	}
	spec, err := cron.ParseCronExpression(s.Cron)
	if err != nil {
		return recurrence{}, ErrInvalid
	}

	return recurrence{spec, zone}, nil
}

// Search each constant-offset interval in UTC order. Project its civil
// calendar onto UTC so the shared cron parser never steps across an offset
// change. At the exclusive end, restart at the first second of the new
// interval. A gap has no matching instant and a fold can match twice.
func (r recurrence) next(from time.Time) time.Time {
	lastYear := from.In(r.zone).Year() + 5 // same horizon as the cron parser
	cursor := from.UTC().Truncate(time.Second).Add(time.Second)
	for cursor.In(r.zone).Year() <= lastYear {
		local := cursor.In(r.zone)
		_, seconds := local.Zone()
		_, end := local.ZoneBounds()
		// Beyond the final TZif transition, Go's extended zone rules may
		// report a 365-day year end on December 31 of a leap year.
		if !end.IsZero() && !end.After(cursor) {
			end = time.Date(cursor.Year()+1, time.January, 1, 0, 0, 0, 0, time.UTC)
		}
		offset := time.Duration(seconds) * time.Second
		// Next is exclusive. Include cursor itself at a transition.
		wall := r.Next(cursor.Add(offset - time.Second))
		if wall.IsZero() {
			return time.Time{}
		}
		at := wall.Add(-offset)
		if end.IsZero() || at.Before(end) {
			if wall.Year() > lastYear {
				return time.Time{}
			}

			return at
		}
		cursor = end.UTC()
	}

	return time.Time{}
}

// latest finds the final due instant in [first, through] without walking
// every missed minute. Next(mid) <= through iff the suffix has a match.
func (r recurrence) latest(first, through time.Time) time.Time {
	// Historical IANA offsets can include seconds. Search whole Unix
	// seconds even though cron matches the start of a local minute.
	for through.After(first) {
		mid := time.Unix(first.Unix()+(through.Unix()-first.Unix())/2, 0).UTC()
		if next := r.next(mid); !next.IsZero() && !next.After(through) {
			first = next
		} else {
			through = mid
		}
	}

	return first
}

// selectDue returns chronological occurrences and the exclusive end of the
// omitted prefix. The current minute is still on time for the skip policy.
func (r recurrence) selectDue(cfg ScheduleStatus, now time.Time) (due []time.Time, gapEnd time.Time) {
	through := now.Truncate(time.Second)
	limit := max(1, cfg.CatchUpLimit)
	due = make([]time.Time, 0, limit)
	for len(due) < limit && !through.Before(cfg.NextDue) {
		last := r.latest(cfg.NextDue, through)
		due = append(due, last)
		if cfg.Policy == Skip && now.Sub(last) >= time.Minute {
			return nil, now.Add(time.Microsecond)
		}
		through = last.Add(-time.Second)
	}
	slices.Reverse(due)

	return due, due[0]
}

func (s Schedule) source() Source {
	return Source{Type: "schedule", Binding: s.ID}
}

func (s Schedule) input(at time.Time) (Input, error) {
	at = at.UTC()
	stamp := at.Format(time.RFC3339)
	fields := struct {
		IntendedAt string `json:"intendedAt"`
		Start      string `json:"windowStart,omitempty"`
		End        string `json:"windowEnd,omitempty"`
	}{IntendedAt: stamp}
	if s.Window != 0 {
		fields.Start = at.Add(-s.Window).Format(time.RFC3339)
		fields.End = stamp
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return Input{}, err
	}

	return Input{
		Tenant: s.Tenant, Source: s.source(), Actor: s.Actor, EventID: "occurrence:" + stamp,
		EventTime: at, Payload: payload,
	}, nil
}

// Only fixed-width schedule fields are emitted. Reject incompatible mappings
// before saving so one broken schedule cannot occupy the head of the queue.
func (s Schedule) validateBinding(snapshot Snapshot, at time.Time) error {
	t := snapshot.Trigger
	if t.Revision != s.Revision || t.Source != s.source() || t.RunAs != s.Principal {
		return ErrUnapproved
	}
	if len(t.Filter) != 0 {
		return ErrInvalid
	}
	in, err := s.input(at)
	if err != nil {
		return err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(in.Payload, &fields); err != nil {
		return err
	}
	_, _, err = snapshot.Resolve(s.Tenant, s.source(), fields)

	return err
}
