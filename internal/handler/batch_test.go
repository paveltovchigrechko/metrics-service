package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
	"github.com/paveltovchigrechko/metrics-service/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func batchOf(t *testing.T) []model.Metrics {
	t.Helper()

	return []model.Metrics{
		{ID: "PollCount", MType: model.Counter, Delta: ptr(int64(5))},
		{ID: "Alloc", MType: model.Gauge, Value: ptr(1.5)},
	}
}

func TestAppHandler_UpdateBatch(t *testing.T) {
	t.Run("saves the batch, sends the audit event and calls the update callback", func(t *testing.T) {
		storage := repository.NewMemStorage()
		notifier := &fakeNotifier{}
		calls := 0
		h := NewHandler(storage, nil, func() error { calls++; return nil }, notifier)

		require.NoError(t, h.UpdateBatch(context.Background(), batchOf(t), "192.168.1.7"))

		counter, err := storage.GetMetrics(context.Background(), "PollCount", model.Counter)
		require.NoError(t, err)
		assert.Equal(t, int64(5), *counter.Delta)
		gauge, err := storage.GetMetrics(context.Background(), "Alloc", model.Gauge)
		require.NoError(t, err)
		assert.Equal(t, 1.5, *gauge.Value)

		assert.Equal(t, 1, calls)
		require.Len(t, notifier.events, 1)
		assert.Equal(t, []string{"PollCount", "Alloc"}, notifier.events[0].Metrics)
		assert.Equal(t, "192.168.1.7", notifier.events[0].IP)
		assert.NotZero(t, notifier.events[0].TS)
	})

	t.Run("a counter is added to the stored value", func(t *testing.T) {
		storage := repository.NewMemStorage()
		h := NewHandler(storage, nil, nil, nil)

		require.NoError(t, h.UpdateBatch(context.Background(), batchOf(t), ""))
		require.NoError(t, h.UpdateBatch(context.Background(), batchOf(t), ""))

		counter, err := storage.GetMetrics(context.Background(), "PollCount", model.Counter)
		require.NoError(t, err)
		assert.Equal(t, int64(10), *counter.Delta)
	})

	t.Run("works without a notifier and a callback", func(t *testing.T) {
		h := NewHandler(repository.NewMemStorage(), nil, nil, nil)

		assert.NoError(t, h.UpdateBatch(context.Background(), batchOf(t), ""))
	})

	t.Run("an empty batch does nothing", func(t *testing.T) {
		notifier := &fakeNotifier{}
		called := false
		storage := &MockStorage{OnSaveBatch: func(context.Context, []model.Metrics) error {
			called = true
			return nil
		}}
		h := NewHandler(storage, nil, func() error { called = true; return nil }, notifier)

		require.NoError(t, h.UpdateBatch(context.Background(), nil, "10.0.0.1"))

		assert.False(t, called)
		assert.Empty(t, notifier.events)
	})

	t.Run("an invalid metric is a validation error and nothing is audited", func(t *testing.T) {
		notifier := &fakeNotifier{}
		called := false
		h := NewHandler(repository.NewMemStorage(), nil, func() error { called = true; return nil }, notifier)

		err := h.UpdateBatch(context.Background(), []model.Metrics{{ID: "", MType: model.Gauge, Value: ptr(1.0)}}, "10.0.0.1")

		require.Error(t, err)
		assert.True(t, model.IsValidationError(err))
		assert.False(t, called)
		assert.Empty(t, notifier.events)
	})

	t.Run("a storage failure is not a validation error", func(t *testing.T) {
		boom := errors.New("disk is gone")
		notifier := &fakeNotifier{}
		storage := &MockStorage{OnSaveBatch: func(context.Context, []model.Metrics) error { return boom }}
		h := NewHandler(storage, nil, nil, notifier)

		err := h.UpdateBatch(context.Background(), batchOf(t), "10.0.0.1")

		require.ErrorIs(t, err, boom)
		assert.False(t, model.IsValidationError(err))
		assert.Empty(t, notifier.events)
	})

	t.Run("an audit failure does not fail the update", func(t *testing.T) {
		h := NewHandler(repository.NewMemStorage(), nil, nil, failingNotifier{})

		assert.NoError(t, h.UpdateBatch(context.Background(), batchOf(t), "10.0.0.1"))
	})

	t.Run("a failing update callback is returned", func(t *testing.T) {
		boom := errors.New("cannot write file")
		h := NewHandler(repository.NewMemStorage(), nil, func() error { return boom }, nil)

		assert.ErrorIs(t, h.UpdateBatch(context.Background(), batchOf(t), ""), boom)
	})
}
