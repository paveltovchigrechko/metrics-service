package proto

import (
	"fmt"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
)

// FromModel converts metrics to their protobuf form. A counter uses Delta and a
// gauge uses Value, because proto3 has no way to tell "0" from "not set".
// A metric with another type is an error.
func FromModel(metrics []model.Metrics) ([]*Metric, error) {
	result := make([]*Metric, 0, len(metrics))

	for i, m := range metrics {
		pm := &Metric{Id: m.ID}

		switch m.MType {
		case model.Counter:
			pm.Type = Metric_COUNTER
			if m.Delta != nil {
				pm.Delta = *m.Delta
			}
		case model.Gauge:
			pm.Type = Metric_GAUGE
			if m.Value != nil {
				pm.Value = *m.Value
			}
		default:
			return nil, fmt.Errorf("metric %d (%q): %w", i, m.ID, model.ErrUnknownMetricsType)
		}

		result = append(result, pm)
	}

	return result, nil
}

// ToModel converts protobuf metrics to model.Metrics. The result carries only
// the field that belongs to the type: Delta for a counter, Value for a gauge.
// It does not check names; the storage does.
//
// A nil metric (wraps model.ErrMetricsIsNil) or a type that is not GAUGE or
// COUNTER (wraps model.ErrUnknownMetricsType) is an error.
func ToModel(metrics []*Metric) ([]model.Metrics, error) {
	result := make([]model.Metrics, 0, len(metrics))

	for i, pm := range metrics {
		if pm == nil {
			return nil, fmt.Errorf("metric %d: %w", i, model.ErrMetricsIsNil)
		}

		m := model.Metrics{ID: pm.GetId()}

		switch pm.GetType() {
		case Metric_COUNTER:
			m.MType = model.Counter
			delta := pm.GetDelta()
			m.Delta = &delta
		case Metric_GAUGE:
			m.MType = model.Gauge
			value := pm.GetValue()
			m.Value = &value
		default:
			return nil, fmt.Errorf("metric %d (%q): %w", i, pm.GetId(), model.ErrUnknownMetricsType)
		}

		result = append(result, m)
	}

	return result, nil
}
