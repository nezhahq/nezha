package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCycleAdjustmentUsageAndAlerts(t *testing.T) {
	db := newCycleTestDB(t, true)
	start := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	history := Transfer{Common: Common{CreatedAt: start.Add(time.Minute)}, ServerID: 1, In: 30, Out: 40}
	require.NoError(t, db.Create(&history).Error)
	for _, tc := range []struct {
		metric     string
		adjustment int64
		want       uint64
	}{
		{"transfer_in_cycle", 10, 45}, {"transfer_out_cycle", -10, 37}, {"transfer_all_cycle", 20, 102}, {"transfer_all_cycle", -100, 0}, {"transfer_all_cycle", 0, 82},
	} {
		rule := Rule{Type: tc.metric, CycleStart: &start, CycleUnit: "hour", CycleInterval: 1, Max: 90, CycleAdjustments: map[uint64]CycleAdjustment{1: {Bytes: tc.adjustment, PeriodStart: start}}}
		stats := newCycleTestStats()
		runtime := RuntimeSnapshot{State: &HostState{NetInTransfer: 5, NetOutTransfer: 7}}
		server := &Server{Common: Common{ID: 1}, Name: "edge"}
		passed, known := rule.EvaluateRuntime(stats, server, runtime, db)
		require.True(t, known)
		require.Equal(t, tc.want <= 90, passed)
		require.Equal(t, tc.want, stats.Transfer[1])
		require.Equal(t, passed, rule.LastCycleStatus[1])
		require.False(t, rule.NextTransferAt[1].After(stats.To))
		// Per-server, even within a single combined rule.
		if tc.metric == "transfer_all_cycle" {
			_, known = rule.EvaluateRuntime(stats, &Server{Common: Common{ID: 2}}, runtime, db)
			require.True(t, known)
			require.Equal(t, uint64(12), stats.Transfer[2])
		}
	}
	var stored Transfer
	require.NoError(t, db.First(&stored, history.ID).Error)
	require.Equal(t, uint64(30), stored.In)
	require.Equal(t, uint64(40), stored.Out)
}

func TestCycleAdjustmentExpiresAtBillingBoundary(t *testing.T) {
	db := newCycleTestDB(t, true)
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour - time.Minute)
	rule := Rule{Type: "transfer_in_cycle", CycleInterval: 1, CycleUnit: "hour", CycleStart: &start, Max: 5, CycleAdjustments: map[uint64]CycleAdjustment{1: {Bytes: 10, PeriodStart: start}}}
	first, end := rule.transferDurationBounds(start.Add(time.Hour - time.Nanosecond))
	require.True(t, first.Equal(start))
	next, _ := rule.transferDurationBounds(end)
	require.True(t, next.Equal(start.Add(time.Hour)))
	stats := newCycleTestStats()
	passed, known := rule.EvaluateRuntime(stats, &Server{Common: Common{ID: 1}}, RuntimeSnapshot{State: &HostState{NetInTransfer: 4}}, db)
	require.True(t, known && passed)
	require.Equal(t, uint64(4), stats.Transfer[1])
	require.True(t, stats.From.Equal(next))
}
