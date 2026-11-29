package handler

import (
	"context"
	"log"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
)

// UpdateBatch saves several metrics received outside the HTTP endpoints, for
// example over gRPC, and does everything UpdatesEndpoint does after decoding:
// it saves the metrics as one batch, sends the audit event for clientIP, and
// calls the synchronous file-save callback if there is one.
//
// An empty batch is a no-op. If a metric is invalid, the error satisfies
// model.IsValidationError and nothing is saved. Any other error is a storage
// or file-save failure. An audit failure is only logged.
func (h *AppHandler) UpdateBatch(ctx context.Context, metrics []model.Metrics, clientIP string) error {
	if len(metrics) == 0 {
		return nil
	}

	if err := h.storage.SaveBatch(ctx, metrics); err != nil {
		return err
	}

	if h.notifier != nil {
		names := make([]string, 0, len(metrics))
		for _, m := range metrics {
			names = append(names, m.ID)
		}
		if err := h.notifier.Notify(newEvent(clientIP, names)); err != nil {
			log.Printf("audit: %v", err) // Audit failure must not fail the update.
		}
	}

	if h.afterSuccessfulUpdate != nil {
		return h.afterSuccessfulUpdate()
	}

	return nil
}
