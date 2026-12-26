package tsdb

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/storage"
	"github.com/stretchr/testify/require"
)

func TestMetricSearchDeadline(t *testing.T) {
	db, err := Open(&Config{DataPath: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	now := time.Now()
	require.NoError(t, db.WriteServerMetrics(&ServerMetrics{
		ServerID: 1, Timestamp: now.Add(-time.Minute), CPU: 42,
	}))
	db.Flush()
	tr := storage.TimeRange{
		MinTimestamp: now.Add(-time.Hour).UnixMilli(),
		MaxTimestamp: now.UnixMilli(),
	}
	filters := storage.NewTagFilters()
	require.NoError(t, filters.Add(nil, []byte(MetricServerCPU), false, false))
	require.NoError(t, filters.Add([]byte("server_id"), []byte("1"), false, false))

	t.Run("expired before index lookup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		search := db.startMetricSearch(ctx, filters, tr)
		defer search.close()
		require.ErrorIs(t, search.Error(), context.DeadlineExceeded)
		require.False(t, search.next())
	})

	// Keep storage and the sample timestamps on the real clock. Only advance
	// the search timer between index lookup and the first block read.
	t.Run("read just before deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			search := db.startMetricSearch(t.Context(), filters, tr)
			defer search.close()
			time.Sleep(30*time.Second - time.Nanosecond)
			synctest.Wait()
			require.True(t, search.next())
			require.False(t, search.next())
			require.NoError(t, search.Error())
		})
	})

	t.Run("timeout before first block and retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			search := db.startMetricSearch(t.Context(), filters, tr)
			defer search.close()
			require.NoError(t, search.Error())

			time.Sleep(30 * time.Second)
			synctest.Wait()
			require.False(t, search.next())
			require.ErrorIs(t, search.Error(), context.DeadlineExceeded)
		})

		points, err := db.QueryServerMetrics(1, MetricServerCPU, Period1Day)
		require.NoError(t, err)
		require.Len(t, points, 1)
		require.Equal(t, 42.0, points[0].Value)
	})
}
