//go:build linux && agentcompat

package dashboard

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/model"
)

func TestMCPTaskPairIsolatesDelayedReceipts(t *testing.T) {
	dashboard := newWaiterDashboard()
	dashboard.mcpReceiptEvents = []MCPReceiptEvent{
		mcpReceiptEvent(1, 2, 9, 7, 100, model.TaskTypeFsWrite, MCPReceiptTask),
		mcpReceiptEvent(2, 2, 9, 7, 100, model.TaskTypeFsWrite, MCPReceiptResult),
		mcpReceiptEvent(3, 2, 9, 8, 101, model.TaskTypeFsWrite, MCPReceiptTask),
		mcpReceiptEvent(4, 2, 9, 7, 102, model.TaskTypeFsRead, MCPReceiptResult),
		mcpReceiptEvent(5, 2, 9, 7, 103, model.TaskTypeFsWrite, MCPReceiptTask),
		mcpReceiptEvent(6, 2, 9, 8, 101, model.TaskTypeFsWrite, MCPReceiptResult),
		mcpReceiptEvent(7, 2, 9, 7, 103, model.TaskTypeFsWrite, MCPReceiptResult),
	}
	cursor := MCPReceiptCursor{Sequence: 2}
	pair, err := dashboard.WaitForMCPTaskPair(t.Context(), cursor, 7, model.TaskTypeFsWrite)
	require.NoError(t, err)
	require.Equal(t, dashboard.mcpReceiptEvents[4], pair.Task)
	require.Equal(t, dashboard.mcpReceiptEvents[6], pair.Result)
	// The original strict waiter must still see the unrelated events.
	_, err = dashboard.WaitForMCPReceiptPairs(t.Context(), cursor, []MCPReceiptExpectation{{ServerID: 7, TaskType: model.TaskTypeFsWrite}})
	require.ErrorContains(t, err, "task receipt mismatch")
}

func TestMCPTaskPairRequiresOneMatchingResult(t *testing.T) {
	dashboard := newWaiterDashboard()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cursor := MCPReceiptCursor{}
	_, err := dashboard.WaitForMCPTaskPair(ctx, cursor, 0, model.TaskTypeFsWrite)
	require.ErrorContains(t, err, "server and task type")
	_, err = dashboard.WaitForMCPTaskPair(ctx, cursor, 7, 0)
	require.ErrorContains(t, err, "server and task type")

	task := mcpReceiptEvent(1, 2, 9, 7, 103, model.TaskTypeFsWrite, MCPReceiptTask)
	result := mcpReceiptEvent(2, 2, 9, 7, 103, model.TaskTypeFsWrite, MCPReceiptResult)
	dashboard.mcpReceiptEvents = []MCPReceiptEvent{task}
	_, err = dashboard.WaitForMCPTaskPair(ctx, cursor, 7, model.TaskTypeFsWrite)
	require.ErrorIs(t, err, context.Canceled)
	dashboard.mcpReceiptEvents = append(dashboard.mcpReceiptEvents, result)
	pair, err := dashboard.WaitForMCPTaskPair(t.Context(), cursor, 7, model.TaskTypeFsWrite)
	require.NoError(t, err)
	require.Equal(t, MCPReceiptPair{Task: task, Result: result}, pair)

	dashboard.mcpReceiptEvents = append(dashboard.mcpReceiptEvents, result)
	_, err = dashboard.WaitForMCPTaskPair(ctx, cursor, 7, model.TaskTypeFsWrite)
	require.ErrorContains(t, err, "more than once")
	result.TaskID++
	dashboard.mcpReceiptEvents = []MCPReceiptEvent{task, result}
	_, err = dashboard.WaitForMCPTaskPair(ctx, cursor, 7, model.TaskTypeFsWrite)
	require.ErrorContains(t, err, "unexpected MCP receipt")
}

func TestMCPReceiptLifecycle_ParsesGenerationScopedTaskAndResultAfterCursor(t *testing.T) {
	// Given
	dashboard := &Dashboard{eventNotify: make(chan struct{}), eventGeneration: 2}
	cursor := dashboard.MCPReceiptCursor()

	// When
	dashboard.processReceiptLineForGeneration(2, fmt.Sprintf("task 9 7 101 %d\n", model.TaskTypeExec))
	dashboard.processReceiptLineForGeneration(2, fmt.Sprintf("result 9 7 101 %d\n", model.TaskTypeExec))
	pairs, err := dashboard.WaitForMCPReceiptPairs(t.Context(), cursor, []MCPReceiptExpectation{{ServerID: 7, TaskType: model.TaskTypeExec}})

	// Then
	require.NoError(t, err)
	require.Len(t, pairs, 1)
	require.Equal(t, uint64(101), pairs[0].Task.TaskID)
	require.Equal(t, pairs[0].Task.TaskID, pairs[0].Result.TaskID)
	require.Equal(t, uint64(2), pairs[0].Task.DashboardGeneration)
	require.Equal(t, uint64(9), pairs[0].Task.GateGeneration)
}

func TestMCPReceiptLifecycle_RejectsDuplicateTaskIDAfterCursor(t *testing.T) {
	// Given
	events := []MCPReceiptEvent{
		{Sequence: 1, DashboardGeneration: 2, GateGeneration: 9, ServerID: 7, TaskID: 101, TaskType: model.TaskTypeExec, Kind: MCPReceiptTask},
		{Sequence: 2, DashboardGeneration: 2, GateGeneration: 9, ServerID: 7, TaskID: 102, TaskType: model.TaskTypeFsRead, Kind: MCPReceiptTask},
		{Sequence: 3, DashboardGeneration: 2, GateGeneration: 9, ServerID: 7, TaskID: 101, TaskType: model.TaskTypeExec, Kind: MCPReceiptResult},
		{Sequence: 4, DashboardGeneration: 2, GateGeneration: 9, ServerID: 7, TaskID: 101, TaskType: model.TaskTypeExec, Kind: MCPReceiptResult},
	}

	// When
	_, _, err := matchMCPReceiptPairs(events, MCPReceiptCursor{}, []MCPReceiptExpectation{{ServerID: 7, TaskType: model.TaskTypeExec}, {ServerID: 7, TaskType: model.TaskTypeFsRead}})

	// Then
	require.Error(t, err)
}

func TestMCPReceiptLifecycle_DiscardsStaleDashboardGeneration(t *testing.T) {
	// Given
	dashboard := &Dashboard{eventNotify: make(chan struct{}), eventGeneration: 2}

	// When
	dashboard.processReceiptLineForGeneration(1, fmt.Sprintf("task 8 7 101 %d\n", model.TaskTypeExec))

	// Then
	require.Empty(t, dashboard.MCPReceiptEventsAfter(MCPReceiptCursor{}))
}

func TestMCPReceiptLifecycle_DoesNotAppendOldGenerationAfterReplacement(t *testing.T) {
	dashboard := &Dashboard{eventNotify: make(chan struct{}), eventGeneration: 2}
	dashboard.processReceiptLineForGeneration(1, fmt.Sprintf("task 8 7 101 %d\n", model.TaskTypeExec))
	require.Empty(t, dashboard.MCPReceiptEventsAfter(MCPReceiptCursor{}))
}
