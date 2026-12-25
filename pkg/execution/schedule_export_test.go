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

// Expected UTC instants are independent of the iterator. Exercise both the
// forward deadline calculation and recovery over the same discontinuity.
func TestScheduleOffsetChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, zone, expr, first, second string
	}{
		{"midnight weekday", "America/Santiago", "0 8 * * 6", "2026-09-05T12:00:00Z", "2026-09-12T11:00:00Z"},
		{"midnight gap", "America/Santiago", "30 0 * * *", "2026-09-05T04:30:00Z", "2026-09-07T03:30:00Z"},
		{"midnight fold", "America/Havana", "0 0 * * *", "2024-11-03T04:00:00Z", "2024-11-03T05:00:00Z"},
		{"fixed offset", "Etc/GMT+5", "0 8 * * *", "2026-01-01T13:00:00Z", "2026-01-02T13:00:00Z"},
		{"quarter hour", "Asia/Kathmandu", "0 8 * * *", "2026-01-01T02:15:00Z", "2026-01-02T02:15:00Z"},
		{"half hour back", "Australia/Lord_Howe", "0 8 * * *", "2026-04-03T21:00:00Z", "2026-04-04T21:30:00Z"},
		{"half hour forward", "Australia/Lord_Howe", "0 8 * * *", "2026-10-02T21:30:00Z", "2026-10-03T21:00:00Z"},
		{"half hour fold", "Australia/Lord_Howe", "45 1 * * *", "2026-04-04T14:45:00Z", "2026-04-04T15:15:00Z"},
		{"half hour gap", "Australia/Lord_Howe", "15 2 * * *", "2026-10-02T15:45:00Z", "2026-10-04T15:15:00Z"},
		{"at transition", "Australia/Lord_Howe", "30 2 * * *", "2026-10-02T16:00:00Z", "2026-10-03T15:30:00Z"},
		{"skipped date", "Pacific/Apia", "0 8 * * *", "2011-12-29T18:00:00Z", "2011-12-30T18:00:00Z"},
		{"second offset", "Europe/Paris", "0 8 * * *", "1900-01-01T07:50:39Z", "1900-01-02T07:50:39Z"},
		{"extended leap year", "America/New_York", "0 8 * * *", "2040-12-30T13:00:00Z", "2040-12-31T13:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := Key{Tenant: "sample", TriggerID: "report"}
			var cfg ScheduleStatus
			cfg.Schedule = Schedule{
				Key: key, ID: "daily", Revision: 1, Actor: "owner", Principal: "runner",
				Zone: tc.zone, Cron: tc.expr, Policy: BoundedCatchUp, CatchUpLimit: 2,
			}
			spec, err := cfg.parse()
			require.NoError(t, err)
			first, err := time.Parse(time.RFC3339, tc.first)
			require.NoError(t, err)
			second, err := time.Parse(time.RFC3339, tc.second)
			require.NoError(t, err)
			require.Equal(t, second, spec.next(first))
			cfg.NextDue = first
			got, _ := spec.selectDue(cfg, second.Add(5*time.Minute))
			require.Equal(t, []time.Time{first, second}, got)
			cfg.Policy, cfg.CatchUpLimit = Skip, 0
			got, _ = spec.selectDue(cfg, second.Add(59*time.Second))
			require.Equal(t, []time.Time{second}, got)
			got, _ = spec.selectDue(cfg, second.Add(time.Minute))
			require.Empty(t, got)
		})
	}
}
