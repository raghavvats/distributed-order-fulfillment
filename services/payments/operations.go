package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
)

// opResult is the stored outcome of a payment operation.
type opResult struct {
	Status   int
	Body     []byte
	Replayed bool
}

// opFunc performs an operation. Returning an error means the outcome is
// unknown or transient: the claim is dropped so the caller may retry.
// Returning a status and body records a final outcome.
type opFunc func(ctx context.Context) (int, []byte, error)

// runOnce guarantees an operation executes at most once per (order,
// operation) pair and per idempotency key. Concurrent duplicates get a 409;
// later duplicates replay the stored response. A claim abandoned by a crashed
// process is taken over once it is older than staleAfter, which is safe
// because every opFunc is itself idempotent.
func (s *Service) runOnce(ctx context.Context, orderID, operation, key, hash string, fn opFunc) (*opResult, error) {
	var opID int64
	for attempt := 0; ; attempt++ {
		err := s.pool.QueryRow(ctx, `
			INSERT INTO payment_operations (order_id, operation, idempotency_key, request_hash, state)
			VALUES ($1, $2, $3, $4, 'PENDING')
			ON CONFLICT DO NOTHING
			RETURNING id`, orderID, operation, key, hash).Scan(&opID)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, errtrace.Wrap(err)
		}

		var (
			existingID     int64
			existingKey    string
			existingHash   string
			state          string
			respStatus     *int
			respBody       []byte
			createdAt      time.Time
			sameOrderAndOp bool
		)
		err = s.pool.QueryRow(ctx, `
			SELECT id, idempotency_key, request_hash, state, response_status, response_body, created_at,
			       (order_id = $2 AND operation = $3)
			FROM payment_operations
			WHERE idempotency_key = $1 OR (order_id = $2 AND operation = $3)
			ORDER BY (idempotency_key = $1) DESC
			LIMIT 1`, key, orderID, operation).
			Scan(&existingID, &existingKey, &existingHash, &state, &respStatus, &respBody, &createdAt, &sameOrderAndOp)
		if errors.Is(err, pgx.ErrNoRows) {
			if attempt < 3 {
				continue // the conflicting claim was just dropped
			}
			return nil, errtrace.Errorf("payment operation %s/%s: claim contended", orderID, operation)
		}
		if err != nil {
			return nil, errtrace.Wrap(err)
		}

		if existingKey == key && (existingHash != hash || !sameOrderAndOp) {
			return nil, httpserver.Unprocessable("idempotency_key_reused",
				"idempotency key was already used with a different request")
		}
		if state == "COMPLETED" {
			return &opResult{Status: *respStatus, Body: respBody, Replayed: true}, nil
		}
		if time.Since(createdAt) < s.staleAfter {
			return nil, httpserver.Conflict("operation_in_progress",
				"an identical payment operation is already in progress")
		}
		tag, err := s.pool.Exec(ctx, `
			UPDATE payment_operations SET created_at = now()
			WHERE id = $1 AND state = 'PENDING' AND created_at = $2`, existingID, createdAt)
		if err != nil {
			return nil, errtrace.Wrap(err)
		}
		if tag.RowsAffected() == 0 {
			return nil, httpserver.Conflict("operation_in_progress",
				"an identical payment operation is already in progress")
		}
		s.log.WarnContext(ctx, "taking over stale payment operation",
			"order_id", orderID, "operation", operation, "operation_id", existingID)
		opID = existingID
		break
	}

	status, body, err := fn(ctx)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, derr := s.pool.Exec(cleanupCtx,
			`DELETE FROM payment_operations WHERE id = $1 AND state = 'PENDING'`, opID); derr != nil {
			s.log.ErrorContext(ctx, "failed to drop payment operation claim", "operation_id", opID, "error", derr.Error())
		}
		return nil, err
	}

	if _, err := s.pool.Exec(ctx, `
		UPDATE payment_operations
		SET state = 'COMPLETED', response_status = $2, response_body = $3::jsonb, completed_at = now()
		WHERE id = $1`, opID, status, string(body)); err != nil {
		return nil, errtrace.Wrap(err)
	}
	return &opResult{Status: status, Body: body}, nil
}

func writeResult(w http.ResponseWriter, res *opResult) error {
	if res.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	return httpserver.WriteRaw(w, res.Status, res.Body)
}
