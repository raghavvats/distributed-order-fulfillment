package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/services/orders/internal/domain"
)

// Sweeper resumes sagas that were interrupted: orders stuck mid-flight are
// compensated, compensation that failed is retried, and confirmed orders
// that never reached fulfillment are handed off again.
type Sweeper struct {
	store       *Store
	saga        *Saga
	log         *slog.Logger
	stuckAfter  time.Duration
	retryLease  time.Duration
	finalizeAge time.Duration
	batch       int
}

func (sw *Sweeper) Run(ctx context.Context) error {
	return errors.Join(
		sw.recoverStuck(ctx),
		sw.retryCompensation(ctx),
		sw.retryFinalize(ctx),
	)
}

func (sw *Sweeper) recoverStuck(ctx context.Context) error {
	ids, err := sw.store.ClaimForRecovery(ctx,
		[]domain.Status{domain.Pending, domain.InventoryReserved, domain.PaymentAuthorized},
		sw.stuckAfter, sw.retryLease, sw.batch)
	if err != nil {
		return err
	}
	for _, id := range ids {
		o, err := sw.store.GetOrder(ctx, id)
		if err != nil {
			return err
		}
		if !o.Status.InFlight() {
			continue
		}
		sw.log.WarnContext(ctx, "compensating stuck order", "order_id", id, "status", o.Status)
		if err := sw.saga.abortQuietly(ctx, id, o.Status, "saga_timeout"); err != nil {
			sw.log.WarnContext(ctx, "stuck order compensation incomplete", "order_id", id, "error", err.Error())
		}
	}
	return nil
}

func (sw *Sweeper) retryCompensation(ctx context.Context) error {
	ids, err := sw.store.ClaimForRecovery(ctx, []domain.Status{domain.Compensating}, 0, sw.retryLease, sw.batch)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := sw.saga.Compensate(ctx, id); err != nil {
			sw.log.WarnContext(ctx, "compensation retry failed", "order_id", id, "error", err.Error())
		}
	}
	return nil
}

func (sw *Sweeper) retryFinalize(ctx context.Context) error {
	ids, err := sw.store.ClaimForRecovery(ctx, []domain.Status{domain.Confirmed}, sw.finalizeAge, sw.retryLease, sw.batch)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := sw.saga.Finalize(ctx, id); err != nil {
			sw.log.WarnContext(ctx, "fulfillment handoff retry failed", "order_id", id, "error", err.Error())
		}
	}
	return nil
}
