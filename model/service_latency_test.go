package model

import (
	"math"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

func TestServiceFormRejectsOutOfRangeLatency(t *testing.T) {
	for field, body := range map[string]string{
		"min_latency": `{"min_latency":-1e39}`,
		"max_latency": `{"max_latency":1e39}`,
	} {
		form := ServiceForm{MinLatency: 1, MaxLatency: 2}
		var typeErr *json.UnmarshalTypeError
		require.ErrorAs(t, json.Unmarshal([]byte(body), &form), &typeErr)
		require.Equal(t, field, typeErr.Field)
		require.Equal(t, float32(1), form.MinLatency)
		require.Equal(t, float32(2), form.MaxLatency)
	}
}

func TestServicePersistenceRejectsNonFiniteLatency(t *testing.T) {
	for _, latency := range []float32{float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN())} {
		require.Error(t, ValidateServiceLatency(latency, 0))
		require.Error(t, ValidateServiceLatency(0, latency))
		require.Error(t, (&Service{Type: TaskTypeHTTPGet, MinLatency: latency}).BeforeSave(nil), "min_latency %v must not be persisted", latency)
		require.Error(t, (&Service{Type: TaskTypeHTTPGet, MaxLatency: latency}).BeforeSave(nil), "max_latency %v must not be persisted", latency)
	}

	require.NoError(t, (&Service{Type: TaskTypeHTTPGet}).BeforeSave(nil))
	require.NoError(t, (&Service{Type: TaskTypeHTTPGet, MinLatency: 1, MaxLatency: math.MaxFloat32}).BeforeSave(nil))
}
