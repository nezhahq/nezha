package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMonthlyTransferBoundsRestoreBillingDay(t *testing.T) {
	zone := time.FixedZone("billing", 8*3600)
	at := func(date string) time.Time {
		day, err := time.ParseInLocation("2006-01-02", date, zone)
		require.NoError(t, err)
		return day.Add(3*time.Hour + 10*time.Minute + 24*time.Second + 42*time.Nanosecond)
	}
	for _, tc := range []struct {
		start, now, from, to string
		interval             uint64
	}{
		{"2026-01-29", "2026-03-30", "2026-03-29", "2026-04-29", 1},
		{"2025-01-29", "2025-02-28", "2025-02-28", "2025-03-29", 1},
		{"2024-01-31", "2024-02-29", "2024-02-29", "2024-03-31", 1},
		{"2024-01-31", "2024-04-30", "2024-04-30", "2024-05-31", 1},
		{"2023-12-31", "2024-03-31", "2024-02-29", "2024-04-30", 2},
		{"2023-12-31", "2024-08-31", "2024-08-31", "2024-10-31", 2},
		{"2024-02-29", "2028-02-28", "2027-02-28", "2028-02-29", 12},
		{"2000-01-28", "2024-02-29", "2024-02-28", "2024-03-28", 1},
		{"2000-01-30", "1999-12-31", "2000-01-30", "2000-02-29", 1},
	} {
		t.Run(tc.start+"_"+tc.now, func(t *testing.T) {
			start := at(tc.start)
			rule := Rule{Type: "transfer_all_cycle", CycleStart: &start, CycleUnit: "Month", CycleInterval: tc.interval}
			from, to := rule.transferDurationBounds(at(tc.now).UTC())
			require.Equal(t, at(tc.from), from)
			require.Equal(t, at(tc.to), to)
			before, until := rule.transferDurationBounds(to.Add(-time.Nanosecond))
			require.Equal(t, from, before)
			require.Equal(t, to, until)
			next, after := rule.transferDurationBounds(to)
			require.Equal(t, to, next)
			require.True(t, after.After(next))
			require.Equal(t, at(tc.start), start)
		})
	}
}

func TestMonthlyTransferIntervalLimits(t *testing.T) {
	start := time.Date(2020, 1, 31, 0, 0, 0, 0, time.UTC)
	rule := Rule{Type: "transfer_in_cycle", CycleStart: &start, CycleUnit: "month"}
	for _, invalid := range []uint64{0, MaxAlertRuleCycleInterval + 1} {
		rule.CycleInterval = invalid
		from, to := rule.transferDurationBounds(start)
		require.Zero(t, from)
		require.Zero(t, to)
	}
	rule.CycleInterval = MaxAlertRuleCycleInterval
	from, to := rule.transferDurationBounds(start)
	require.Equal(t, start, from)
	require.Equal(t, int(MaxAlertRuleCycleInterval), 12*(to.Year()-from.Year())+int(to.Month()-from.Month()))
	require.True(t, to.Day() >= 28)
}
