package singleton

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

func TestScheduledServiceUsesCommittedGroups(t *testing.T) {
	ss := newServiceMonitorSecurityHarness(t)
	probes := make(chan *model.Service, 1)
	ss.dispatchBus = probes
	probe := &model.Service{
		Common: model.Common{ID: 10, UserID: 100}, Name: "regional latency",
		Type: model.TaskTypeTCPPing, Target: "example.invalid:443", Duration: 600,
		Cover: model.ServiceCoverIgnoreAll, ServerGroupIDs: []uint64{1, 2},
	}
	addServiceMonitorSecurityService(t, ss, probe)
	ss.UpdateServiceList()
	job := CronShared.Entry(probe.CronJobID).Job
	require.NotNil(t, job)
	remaining := []uint64{2}
	ss.UpdateServerGroups(map[uint64][]uint64{probe.ID: remaining})
	remaining[0] = 3
	job.Run()
	require.Len(t, probes, 1)
	scheduled := <-probes
	require.Equal(t, []uint64{2}, scheduled.ServerGroupIDs)
	require.Same(t, scheduled, ss.GetSortedList()[0])
	require.Equal(t, []uint64{1, 2}, probe.ServerGroupIDs)
	ss.Delete([]uint64{probe.ID})
	job.Run()
	require.Empty(t, probes)
}
