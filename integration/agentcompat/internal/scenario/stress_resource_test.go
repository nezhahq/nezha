//go:build linux

package scenario

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	processharness "github.com/nezhahq/nezha/integration/agentcompat/internal/process"
)

func TestStress_RejectsLeakedFD(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	for index := range input.End.Samples {
		input.End.Samples[index].NonStdioFDCount++
	}

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsSingleSampleFDTransient(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[4].NonStdioFDCount++

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_AcceptsRecoveredBaselineFDTransient(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.Baseline.Samples[1].NonStdioFDCount = 9

	evaluation, err := EvaluateStressResource(input)

	require.NoError(t, err)
	require.Equal(t, 3, evaluation.Baseline.NonStdioFDs)
	require.Equal(t, 3, evaluation.End.NonStdioFDs)
}

func TestStress_RejectsSingleSampleDescendantTransient(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[4].DescendantCount++
	_, err := EvaluateStressResource(input)
	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsSingleSampleTCPTransient(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[4].TCPListenerCount++
	_, err := EvaluateStressResource(input)
	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsSingleSampleTCP6Transient(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[4].TCP6ListenerCount++
	_, err := EvaluateStressResource(input)
	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsDecreasedDescendants(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	for index := range input.End.Samples {
		input.End.Samples[index].DescendantCount = 0
		input.Baseline.Samples[index].DescendantCount = 1
	}

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsDecreasedFDs(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	for index := range input.End.Samples {
		input.End.Samples[index].NonStdioFDCount = 2
		input.Baseline.Samples[index].NonStdioFDCount = 3
	}

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsDecreasedTCPListeners(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	for index := range input.End.Samples {
		input.End.Samples[index].TCPListenerCount = 0
		input.Baseline.Samples[index].TCPListenerCount = 1
	}

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsDecreasedTCP6Listeners(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	for index := range input.End.Samples {
		input.End.Samples[index].TCP6ListenerCount = 0
		input.Baseline.Samples[index].TCP6ListenerCount = 1
	}

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_RejectsDashboardRSSOverLimit(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[4].RSSBytes = 100 + 67108865

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressRSSLimit)
}

func TestStress_RejectsAgentRSSOverLimit(t *testing.T) {
	agent, err := NewStressAgentOrdinal(4)
	require.NoError(t, err)
	identity, err := NewStressAgentProcess(agent, 404)
	require.NoError(t, err)
	input := StressProcessWindows{Process: identity, Baseline: stressWindow(404, 100), End: stressWindow(404, 100+33554433)}

	_, err = EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressRSSLimit)
}

func TestStress_RejectsVanishedPID(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples[2].PID = 0

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressProcessWindow)
}

func TestStress_RejectsIncompleteSampleWindow(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.End.Samples = input.End.Samples[:4]

	_, err := EvaluateStressResource(input)

	require.ErrorIs(t, err, ErrStressProcessWindow)
}

func TestStress_UsesFinalCountSampleButWindowRSSMaximum(t *testing.T) {
	input := stressDashboardResourceFixture(100)
	input.Baseline.Samples[0].NonStdioFDCount = 4
	input.End.Samples[0].NonStdioFDCount = 4
	input.End.Samples[4].RSSBytes = 110

	evaluation, err := EvaluateStressResource(input)

	require.NoError(t, err)
	require.Equal(t, uint64(10), evaluation.RSSDeltaBytes)
}

func stressDashboardResourceFixture(rss uint64) StressProcessWindows {
	identity, err := NewStressDashboardProcess(101)
	if err != nil {
		panic(err)
	}
	return StressProcessWindows{Process: identity, Baseline: stressWindow(101, rss), End: stressWindow(101, rss)}
}

func stressWindow(pid int, rss uint64) processharness.Window {
	samples := make([]processharness.Sample, 5)
	for index := range samples {
		samples[index] = processharness.Sample{PID: pid, RSSBytes: rss, NonStdioFDCount: 3, TCPListenerCount: 1}
	}
	return processharness.Window{PID: pid, Samples: samples}
}

func stressWindowWithFDs(pid int, rss uint64, fds []int) processharness.Window {
	samples := make([]processharness.Sample, len(fds))
	for index, fd := range fds {
		samples[index] = processharness.Sample{PID: pid, RSSBytes: rss, NonStdioFDCount: fd, TCPListenerCount: 2}
	}
	return processharness.Window{PID: pid, Samples: samples}
}

func TestStress_SettledWindowAcceptsFinalSampleTransientPlusOneFD(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})
	initialEnd := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
	extraFDs := []int{33}
	extraCalls := 0

	settledEnd, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initialEnd, nil
		},
		func(pid int, captureFDObservations bool) (processharness.Sample, error) {
			require.Equal(t, 101, pid)
			require.False(t, captureFDObservations)
			require.Less(t, extraCalls, len(extraFDs))
			fd := extraFDs[extraCalls]
			extraCalls++
			return processharness.Sample{PID: pid, RSSBytes: 100, NonStdioFDCount: fd, TCPListenerCount: 2}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, 1, extraCalls)
	require.Equal(t, []int{33, 33, 33, 34, 33}, windowFDCounts(settledEnd))
	evaluation, err := EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
	require.NoError(t, err)
	require.Equal(t, 33, evaluation.Baseline.NonStdioFDs)
	require.Equal(t, 33, evaluation.End.NonStdioFDs)
}

func TestStress_SettledWindowAcceptsBackToBackTransientPlusOneFD(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})
	initialEnd := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
	extraFDs := []int{34, 33}
	extraCalls := 0

	settledEnd, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initialEnd, nil
		},
		func(pid int, _ bool) (processharness.Sample, error) {
			fd := extraFDs[extraCalls]
			extraCalls++
			return processharness.Sample{PID: pid, RSSBytes: 100, NonStdioFDCount: fd, TCPListenerCount: 2}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, 2, extraCalls)
	require.Equal(t, []int{33, 33, 34, 34, 33}, windowFDCounts(settledEnd))
	_, err = EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
	require.NoError(t, err)
}

func TestStress_SettledWindowRejectsSustainedFDGrowth(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})
	initialEnd := stressWindowWithFDs(101, 100, []int{33, 34, 35, 36, 37})
	extraCalls := 0

	settledEnd, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initialEnd, nil
		},
		func(pid int, _ bool) (processharness.Sample, error) {
			extraCalls++
			return processharness.Sample{PID: pid, RSSBytes: 100, NonStdioFDCount: 37 + extraCalls, TCPListenerCount: 2}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, stressResourceSettleMaxExtraSamples, extraCalls)
	require.Equal(t, []int{37, 38, 39, 40, 41}, windowFDCounts(settledEnd))
	_, err = EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_SettledWindowRejectsPersistentLateOnsetFDLeak(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})
	initialEnd := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
	extraCalls := 0

	settledEnd, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initialEnd, nil
		},
		func(pid int, _ bool) (processharness.Sample, error) {
			extraCalls++
			return processharness.Sample{PID: pid, RSSBytes: 100, NonStdioFDCount: 34, TCPListenerCount: 2}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, stressResourceSettleMaxExtraSamples, extraCalls)
	require.Equal(t, []int{34, 34, 34, 34, 34}, windowFDCounts(settledEnd))
	_, err = EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
	require.ErrorIs(t, err, ErrStressResourceDrift)
}

func TestStress_SettledWindowTakesNoExtraSamplesForSteadyOrConstantLeak(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})

	for _, testCase := range []struct {
		name    string
		endFDs  []int
		wantErr error
	}{
		{name: "steady", endFDs: []int{33, 33, 33, 33, 33}},
		{name: "constant_leak", endFDs: []int{34, 34, 34, 34, 34}, wantErr: ErrStressResourceDrift},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			extraCalls := 0
			settledEnd, err := captureSettledStressWindow(
				t.Context(),
				processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
				stressResourceSettleMaxExtraSamples,
				func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
					return stressWindowWithFDs(101, 100, testCase.endFDs), nil
				},
				func(int, bool) (processharness.Sample, error) {
					extraCalls++
					return processharness.Sample{}, errors.New("unexpected extra sample")
				},
			)
			require.NoError(t, err)
			require.Zero(t, extraCalls)
			_, evalErr := EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
			if testCase.wantErr != nil {
				require.ErrorIs(t, evalErr, testCase.wantErr)
			} else {
				require.NoError(t, evalErr)
			}
		})
	}
}

func TestStress_SettledWindowForwardsFDObservationFlagAndObserverErrors(t *testing.T) {
	observerErr := errors.New("journal still held")
	initial := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
	observedCaptureFlag := false

	window, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{
			PID:                   101,
			Interval:              time.Nanosecond,
			CaptureFDObservations: true,
			ObserveSample: func(_ context.Context, sample processharness.Sample) error {
				require.Equal(t, 33, sample.NonStdioFDCount)
				return observerErr
			},
		},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initial, nil
		},
		func(pid int, captureFDObservations bool) (processharness.Sample, error) {
			observedCaptureFlag = captureFDObservations
			return processharness.Sample{PID: pid, RSSBytes: 100, NonStdioFDCount: 33, TCPListenerCount: 2}, nil
		},
	)

	require.ErrorIs(t, err, observerErr)
	require.True(t, observedCaptureFlag)
	require.Equal(t, []int{33, 33, 33, 34, 33}, windowFDCounts(window))
}

func TestStress_SettledWindowPreservesEndRSSPeakWhenFinalFDRecovers(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	baseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 33})
	const overLimitRSS uint64 = 100 + 67108865

	for _, testCase := range []struct {
		name        string
		extraFDs    []int
		extraRSS    []uint64
		wantSampleR []uint64
	}{
		{
			name:        "single_shift",
			extraFDs:    []int{33},
			extraRSS:    []uint64{105},
			wantSampleR: []uint64{101, 102, 103, 104, 105},
		},
		{
			name:        "multi_shift",
			extraFDs:    []int{34, 33},
			extraRSS:    []uint64{105, 106},
			wantSampleR: []uint64{102, 103, 104, 105, 106},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			initialEnd := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
			initialEnd.Samples[0].RSSBytes = overLimitRSS
			initialEnd.Samples[1].RSSBytes = 101
			initialEnd.Samples[2].RSSBytes = 102
			initialEnd.Samples[3].RSSBytes = 103
			initialEnd.Samples[4].RSSBytes = 104
			extraCalls := 0

			settledEnd, err := captureSettledStressWindow(
				t.Context(),
				processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
				stressResourceSettleMaxExtraSamples,
				func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
					return initialEnd, nil
				},
				func(pid int, _ bool) (processharness.Sample, error) {
					fd := testCase.extraFDs[extraCalls]
					rss := testCase.extraRSS[extraCalls]
					extraCalls++
					return processharness.Sample{PID: pid, RSSBytes: rss, NonStdioFDCount: fd, TCPListenerCount: 2}, nil
				},
			)

			require.NoError(t, err)
			require.Equal(t, len(testCase.extraFDs), extraCalls)
			require.Equal(t, 33, settledEnd.Samples[len(settledEnd.Samples)-1].NonStdioFDCount)
			require.Equal(t, overLimitRSS, settledEnd.PeakRSSBytes)
			require.Equal(t, testCase.wantSampleR, windowRSSBytes(settledEnd))
			_, err = EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: baseline, End: settledEnd})
			require.ErrorIs(t, err, ErrStressRSSLimit)
		})
	}
}

func TestStress_SettledWindowPreservesBaselineRSSPeakWhenFinalFDRecovers(t *testing.T) {
	identity, err := NewStressDashboardProcess(101)
	require.NoError(t, err)
	initialBaseline := stressWindowWithFDs(101, 100, []int{33, 33, 33, 33, 34})
	initialBaseline.Samples[0].RSSBytes = 500
	initialBaseline.Samples[1].RSSBytes = 101
	initialBaseline.Samples[2].RSSBytes = 102
	initialBaseline.Samples[3].RSSBytes = 103
	initialBaseline.Samples[4].RSSBytes = 104
	end := stressWindowWithFDs(101, 500+67108864, []int{33, 33, 33, 33, 33})

	settledBaseline, err := captureSettledStressWindow(
		t.Context(),
		processharness.WindowSpec{PID: 101, Interval: time.Nanosecond},
		stressResourceSettleMaxExtraSamples,
		func(context.Context, processharness.WindowSpec) (processharness.Window, error) {
			return initialBaseline, nil
		},
		func(pid int, _ bool) (processharness.Sample, error) {
			return processharness.Sample{PID: pid, RSSBytes: 105, NonStdioFDCount: 33, TCPListenerCount: 2}, nil
		},
	)

	require.NoError(t, err)
	require.Equal(t, uint64(500), settledBaseline.PeakRSSBytes)
	require.Equal(t, []uint64{101, 102, 103, 104, 105}, windowRSSBytes(settledBaseline))
	evaluation, err := EvaluateStressResource(StressProcessWindows{Process: identity, Baseline: settledBaseline, End: end})
	require.NoError(t, err)
	require.Equal(t, uint64(500), evaluation.Baseline.RSSBytes)
	require.Equal(t, uint64(67108864), evaluation.RSSDeltaBytes)
}

func windowRSSBytes(window processharness.Window) []uint64 {
	rss := make([]uint64, len(window.Samples))
	for index, sample := range window.Samples {
		rss[index] = sample.RSSBytes
	}
	return rss
}

func windowFDCounts(window processharness.Window) []int {
	counts := make([]int, len(window.Samples))
	for index, sample := range window.Samples {
		counts[index] = sample.NonStdioFDCount
	}
	return counts
}
