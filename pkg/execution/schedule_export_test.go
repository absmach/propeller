package execution

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const DueSchedulesSQL = dueSchedulesSQL

// Compare the bounded suffix search with enumeration on a short calendar
// containing weekends and a repeated local hour. No PostgreSQL required.
func TestScheduleCalendar(t *testing.T) {
	t.Parallel()
	key := Key{Tenant: "sample", TriggerID: "report"}
	var cfg ScheduleStatus
	cfg.Schedule = Schedule{
		Key: key, ID: "daily", Revision: 1,
		Actor: "owner", Principal: "runner", Zone: "America/New_York",
		Cron: "0,30 1,8 * * 0,2,4", Policy: BoundedCatchUp, CatchUpLimit: MaxCatchUp,
	}
	spec, err := cfg.parse()
	require.NoError(t, err)
	cfg.NextDue = spec.next(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	now := time.Date(2026, 11, 1, 7, 5, 0, 0, time.UTC)
	var all []time.Time
	for at := cfg.NextDue; !at.After(now); at = spec.next(at) {
		all = append(all, at)
	}
	require.Greater(t, len(all), MaxCatchUp)
	for limit := 1; limit <= MaxCatchUp; limit++ {
		cfg.CatchUpLimit = limit
		got, until := spec.selectDue(cfg, now)
		want := all[len(all)-limit:]
		require.Equal(t, want, got)
		require.Equal(t, want[0], until)
	}
}
