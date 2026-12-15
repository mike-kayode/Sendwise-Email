package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Server) RunKumoWebhookProcessor(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		processed, err := s.processOneKumoWebhookBatch(ctx)
		if err != nil {
			s.logger.Error("process persisted KumoMTA webhook batch", "error", err)
		}
		if processed && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) processOneKumoWebhookBatch(ctx context.Context) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin KumoMTA webhook batch transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var id int64
	var payload []byte
	err = tx.QueryRow(ctx, `
		SELECT id, payload
		FROM kumomta_webhook_batches
		WHERE next_attempt_at <= now()
		ORDER BY id
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	`).Scan(&id, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit empty KumoMTA webhook batch transaction: %w", err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim KumoMTA webhook batch: %w", err)
	}

	records, err := decodeKumoLogRecords(payload)
	if err == nil {
		for _, record := range records {
			if _, recognized := mapKumoJourneyType(telemetryString(record, "type")); !recognized {
				continue
			}
			if err := applyKumoLogRecord(ctx, tx, record); err != nil {
				err = fmt.Errorf("apply KumoMTA event: %w", err)
				break
			}
		}
	}
	if err != nil {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			return false, fmt.Errorf("rollback failed KumoMTA webhook batch: %w", rollbackErr)
		}
		_, retryErr := s.pool.Exec(ctx, `
			UPDATE kumomta_webhook_batches
			SET attempts = attempts + 1,
			    next_attempt_at = now() + LEAST(
			        interval '30 minutes',
			        interval '1 minute' * power(2.0::double precision, LEAST(attempts, 4)::double precision)
			    ),
			    last_error = left($2::text, 1000)
			WHERE id = $1::bigint
		`, id, err.Error())
		if retryErr != nil {
			return false, fmt.Errorf("schedule KumoMTA webhook batch retry: %w (processing error: %v)", retryErr, err)
		}
		s.logger.Warn("retry KumoMTA webhook batch", "batch_id", id, "error", err)
		return false, nil
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM kumomta_webhook_batches
		WHERE id = $1::bigint
	`, id); err != nil {
		return false, fmt.Errorf("delete processed KumoMTA webhook batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit processed KumoMTA webhook batch: %w", err)
	}
	return true, nil
}
