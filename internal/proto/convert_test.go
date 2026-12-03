package proto_test

import (
	"testing"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }

func TestFromModel(t *testing.T) {
	got, err := pb.FromModel([]model.Metrics{
		{ID: "PollCount", MType: model.Counter, Delta: int64Ptr(7)},
		{ID: "Alloc", MType: model.Gauge, Value: float64Ptr(1.5)},
		{ID: "Zero", MType: model.Gauge, Value: float64Ptr(0)},
	})

	require.NoError(t, err)
	require.Len(t, got, 3)

	assert.Equal(t, "PollCount", got[0].GetId())
	assert.Equal(t, pb.Metric_COUNTER, got[0].GetType())
	assert.Equal(t, int64(7), got[0].GetDelta())
	assert.Zero(t, got[0].GetValue())

	assert.Equal(t, "Alloc", got[1].GetId())
	assert.Equal(t, pb.Metric_GAUGE, got[1].GetType())
	assert.Equal(t, 1.5, got[1].GetValue())
	assert.Zero(t, got[1].GetDelta())

	assert.Equal(t, pb.Metric_GAUGE, got[2].GetType())
}

func TestFromModel_Empty(t *testing.T) {
	got, err := pb.FromModel(nil)

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFromModel_UnknownType(t *testing.T) {
	got, err := pb.FromModel([]model.Metrics{{ID: "X", MType: "histogram"}})

	require.ErrorIs(t, err, model.ErrUnknownMetricsType)
	assert.Nil(t, got)
}

func TestToModel(t *testing.T) {
	got, err := pb.ToModel([]*pb.Metric{
		{Id: "PollCount", Type: pb.Metric_COUNTER, Delta: 7},
		{Id: "Alloc", Type: pb.Metric_GAUGE, Value: 1.5},
		{Id: "Zero", Type: pb.Metric_GAUGE},
		{Id: "ZeroCounter", Type: pb.Metric_COUNTER},
	})

	require.NoError(t, err)
	require.Len(t, got, 4)

	// A counter has only Delta and a gauge only Value, as the storage expects.
	assert.Equal(t, model.Metrics{ID: "PollCount", MType: model.Counter, Delta: int64Ptr(7)}, got[0])
	assert.Equal(t, model.Metrics{ID: "Alloc", MType: model.Gauge, Value: float64Ptr(1.5)}, got[1])
	assert.Equal(t, model.Metrics{ID: "Zero", MType: model.Gauge, Value: float64Ptr(0)}, got[2])
	assert.Equal(t, model.Metrics{ID: "ZeroCounter", MType: model.Counter, Delta: int64Ptr(0)}, got[3])

	for _, m := range got {
		assert.NoError(t, model.ValidateMetrics(&m))
	}
}

func TestToModel_Errors(t *testing.T) {
	t.Run("unknown type", func(t *testing.T) {
		got, err := pb.ToModel([]*pb.Metric{{Id: "X", Type: pb.Metric_MType(42)}})

		require.ErrorIs(t, err, model.ErrUnknownMetricsType)
		assert.True(t, model.IsValidationError(err))
		assert.Nil(t, got)
	})

	t.Run("nil metric", func(t *testing.T) {
		got, err := pb.ToModel([]*pb.Metric{{Id: "A", Type: pb.Metric_GAUGE}, nil})

		require.ErrorIs(t, err, model.ErrMetricsIsNil)
		assert.Nil(t, got)
	})
}

func TestRoundTrip(t *testing.T) {
	in := []model.Metrics{
		{ID: "PollCount", MType: model.Counter, Delta: int64Ptr(-3)},
		{ID: "Alloc", MType: model.Gauge, Value: float64Ptr(123456.789)},
	}

	protoMetrics, err := pb.FromModel(in)
	require.NoError(t, err)
	out, err := pb.ToModel(protoMetrics)

	require.NoError(t, err)
	assert.Equal(t, in, out)
}
