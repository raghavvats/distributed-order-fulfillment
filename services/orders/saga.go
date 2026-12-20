package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/services/orders/internal/domain"
)

// Saga orchestrates order placement across inventory, payments and
// fulfillment. Each forward step has a compensating action:
//
//	reserve inventory   <-> release reservation
//	authorize payment   <-> void authorization
//	request fulfillment <-> cancel shipment (customer cancellation only)
//
// Forward progress and compensation are both recorded on the order row, so a
// crashed or interrupted saga is resumed by the recovery sweeper.
type Saga struct {
	store   *Store
	clients *Clients
	log     *slog.Logger
}

// Outcome is the HTTP response produced for an order submission.
type Outcome struct {
	Status int
	Body   []byte
}

func orderOutcome(status int, o *Order) Outcome {
	b, _ := json.Marshal(o)
	return Outcome{Status: status, Body: b}
}

func errorOutcome(e *httpserver.Error, o *Order) Outcome {
	if o != nil {
		e = e.WithDetails(map[string]any{"order": o})
	}
	return Outcome{Status: e.Status, Body: httpserver.ErrorBody(e)}
}

// Execute runs the forward path for a freshly created PENDING order and
// returns the response to send to the customer.
func (s *Saga) Execute(ctx context.Context, o *Order) (Outcome, error) {
	// Step 1: reserve inventory.
	res, err := s.clients.Reserve(ctx, o)
	if err != nil {
		if isRejection(err) {
			de, _ := asDownstream(err)
			if err := s.store.Transition(ctx, o.ID, domain.Pending, domain.Failed, TransitionOpts{Reason: de.Code}); err != nil {
				return Outcome{}, err
			}
			s.log.InfoContext(ctx, "order rejected by inventory", "order_id", o.ID, "reason", de.Code)
			return s.rejection(ctx, o.ID, de)
		}
		s.log.WarnContext(ctx, "inventory reservation failed", "order_id", o.ID, "error", err.Error())
		return s.abort(ctx, o.ID, domain.Pending, "inventory_unavailable",
			httpserver.NewError(http.StatusServiceUnavailable, "inventory_unavailable", "inventory service is unavailable"))
	}
	if res.Status != "ACTIVE" {
		return s.abort(ctx, o.ID, domain.Pending, "reservation_released",
			httpserver.Conflict("reservation_released", "inventory reservation is no longer active"))
	}

	prices := make(map[string]int, len(res.Items))
	for _, it := range res.Items {
		prices[it.SKU] = it.UnitPriceCents
	}
	total := res.TotalCents
	if err := s.store.Transition(ctx, o.ID, domain.Pending, domain.InventoryReserved,
		TransitionOpts{TotalCents: &total, UnitPrices: prices}); err != nil {
		return s.lost(ctx, o.ID, err)
	}
	o.TotalCents = &total

	// Step 2: authorize payment.
	if err := s.store.SetFlag(ctx, o.ID, FlagPaymentAttempted); err != nil {
		return Outcome{}, err
	}
	if _, err := s.clients.AuthorizePayment(ctx, o); err != nil {
		if isRejection(err, http.StatusPaymentRequired) {
			s.log.InfoContext(ctx, "payment declined", "order_id", o.ID)
			return s.abort(ctx, o.ID, domain.InventoryReserved, "payment_declined",
				httpserver.NewError(http.StatusPaymentRequired, "payment_declined", "payment was declined"))
		}
		if isRejection(err) {
			de, _ := asDownstream(err)
			return s.abort(ctx, o.ID, domain.InventoryReserved, "payment_"+de.Code,
				httpserver.Conflict("payment_rejected", de.Message))
		}
		s.log.WarnContext(ctx, "payment authorization failed", "order_id", o.ID, "error", err.Error())
		return s.abort(ctx, o.ID, domain.InventoryReserved, "payment_unavailable",
			httpserver.NewError(http.StatusServiceUnavailable, "payment_unavailable", "payment service is unavailable"))
	}
	if err := s.store.Transition(ctx, o.ID, domain.InventoryReserved, domain.PaymentAuthorized, TransitionOpts{}); err != nil {
		return s.lost(ctx, o.ID, err)
	}
	if err := s.store.Transition(ctx, o.ID, domain.PaymentAuthorized, domain.Confirmed, TransitionOpts{}); err != nil {
		return s.lost(ctx, o.ID, err)
	}
	s.log.InfoContext(ctx, "order confirmed", "order_id", o.ID, "total_cents", total)

	// Step 3: commit stock and hand off to fulfillment. Failures here do not
	// fail the order; the sweeper retries them.
	if err := s.Finalize(ctx, o.ID); err != nil {
		s.log.WarnContext(ctx, "order finalisation deferred", "order_id", o.ID, "error", err.Error())
	}

	final, err := s.store.GetOrder(ctx, o.ID)
	if err != nil {
		return Outcome{}, err
	}
	return orderOutcome(http.StatusCreated, final), nil
}

// rejection builds the response for an order that inventory refused.
func (s *Saga) rejection(ctx context.Context, id string, de *DownstreamError) (Outcome, error) {
	if err := s.store.SetFlag(ctx, id, FlagInventoryReleased); err != nil {
		return Outcome{}, err
	}
	o, err := s.store.GetOrder(ctx, id)
	if err != nil {
		return Outcome{}, err
	}
	e := httpserver.NewError(de.Status, de.Code, de.Message)
	if len(de.Details) > 0 {
		e = e.WithDetails(map[string]any{"order": o, "inventory": de.Details})
		return Outcome{Status: e.Status, Body: httpserver.ErrorBody(e)}, nil
	}
	return errorOutcome(e, o), nil
}

// abort moves the order into COMPENSATING and attempts compensation
// immediately; anything left over is retried by the sweeper.
func (s *Saga) abort(ctx context.Context, id string, from domain.Status, reason string, apiErr *httpserver.Error) (Outcome, error) {
	if err := s.store.Transition(ctx, id, from, domain.Compensating, TransitionOpts{Reason: reason}); err != nil {
		return s.lost(ctx, id, err)
	}
	if err := s.Compensate(ctx, id); err != nil {
		s.log.WarnContext(ctx, "compensation incomplete, will retry", "order_id", id, "error", err.Error())
	}
	o, err := s.store.GetOrder(ctx, id)
	if err != nil {
		return Outcome{}, err
	}
	return errorOutcome(apiErr, o), nil
}

// lost handles a transition that raced with another actor (typically the
// recovery sweeper): report the order's current state.
func (s *Saga) lost(ctx context.Context, id string, err error) (Outcome, error) {
	if !errors.Is(err, ErrStaleTransition) {
		return Outcome{}, err
	}
	o, gerr := s.store.GetOrder(ctx, id)
	if gerr != nil {
		return Outcome{}, gerr
	}
	s.log.WarnContext(ctx, "order changed state during processing", "order_id", id, "status", o.Status)
	return errorOutcome(httpserver.Conflict("order_state_changed", "order was modified concurrently"), o), nil
}

// Compensate undoes every forward step of a COMPENSATING order and then
// moves it to FAILED (or CANCELLED when the customer asked). It is
// idempotent and safe to run concurrently with itself.
func (s *Saga) Compensate(ctx context.Context, id string) error {
	o, err := s.store.GetOrder(ctx, id)
	if err != nil {
		return err
	}
	if o.Status != domain.Compensating {
		return nil
	}
	reason := "compensation"
	if o.FailureReason != nil {
		reason = *o.FailureReason
	}

	var errs []error
	if !o.InventoryReleased {
		if err := s.clients.ReleaseReservation(ctx, id, reason); err != nil {
			errs = append(errs, err)
		} else if err := s.store.SetFlag(ctx, id, FlagInventoryReleased); err != nil {
			errs = append(errs, err)
		} else {
			o.InventoryReleased = true
		}
	}
	if !o.PaymentVoided {
		err := error(nil)
		if o.PaymentAttempted {
			err = s.clients.VoidPayment(ctx, id)
			if isRejection(err, http.StatusConflict) {
				// Captured payments cannot be voided; this needs a refund.
				s.log.ErrorContext(ctx, "payment already captured during compensation", "order_id", id)
				err = nil
			}
		}
		if err != nil {
			errs = append(errs, err)
		} else if err := s.store.SetFlag(ctx, id, FlagPaymentVoided); err != nil {
			errs = append(errs, err)
		} else {
			o.PaymentVoided = true
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	final := domain.Failed
	if o.CancelRequested {
		final = domain.Cancelled
	}
	if err := s.store.Transition(ctx, id, domain.Compensating, final, TransitionOpts{}); err != nil && !errors.Is(err, ErrStaleTransition) {
		return err
	}
	s.log.InfoContext(ctx, "order compensated", "order_id", id, "status", final, "reason", reason)
	return nil
}

// Finalize commits the inventory reservation of a CONFIRMED order and
// requests fulfillment.
func (s *Saga) Finalize(ctx context.Context, id string) error {
	o, err := s.store.GetOrder(ctx, id)
	if err != nil {
		return err
	}
	if o.Status != domain.Confirmed {
		return nil
	}
	if !o.ReservationCommitted {
		if err := s.clients.CommitReservation(ctx, id); err != nil {
			if isRejection(err, http.StatusConflict, http.StatusNotFound) {
				s.log.ErrorContext(ctx, "reservation lost before commit", "order_id", id, "error", err.Error())
				return s.abortQuietly(ctx, id, domain.Confirmed, "reservation_lost")
			}
			return err
		}
		if err := s.store.SetFlag(ctx, id, FlagReservationCommitted); err != nil {
			return err
		}
	}
	if err := s.clients.RequestShipment(ctx, o); err != nil {
		if isRejection(err) {
			s.log.ErrorContext(ctx, "fulfillment rejected order", "order_id", id, "error", err.Error())
			return s.abortQuietly(ctx, id, domain.Confirmed, "fulfillment_rejected")
		}
		return err
	}
	if err := s.store.Transition(ctx, id, domain.Confirmed, domain.FulfillmentRequested, TransitionOpts{}); err != nil && !errors.Is(err, ErrStaleTransition) {
		return err
	}
	return nil
}

func (s *Saga) abortQuietly(ctx context.Context, id string, from domain.Status, reason string) error {
	if err := s.store.Transition(ctx, id, from, domain.Compensating, TransitionOpts{Reason: reason}); err != nil {
		if errors.Is(err, ErrStaleTransition) {
			return nil
		}
		return err
	}
	return s.Compensate(ctx, id)
}

// Cancel handles a customer cancellation. Orders can be cancelled until the
// warehouse starts processing the shipment.
func (s *Saga) Cancel(ctx context.Context, o *Order) (*Order, error) {
	switch o.Status {
	case domain.Cancelled:
		return o, nil
	case domain.Failed, domain.Fulfilled:
		return nil, httpserver.Conflict("order_not_cancellable", "order is already "+string(o.Status))
	case domain.Pending, domain.InventoryReserved, domain.PaymentAuthorized, domain.Compensating:
		return nil, httpserver.Conflict("order_in_progress", "order is being processed; retry shortly")
	}

	if err := s.clients.CancelShipment(ctx, o.ID); err != nil {
		switch {
		case isRejection(err, http.StatusNotFound):
			// No shipment was created yet.
		case isRejection(err, http.StatusConflict):
			return nil, httpserver.Conflict("order_already_shipped", "the shipment is already being processed")
		case isRejection(err):
			return nil, httpserver.NewError(http.StatusBadGateway, "fulfillment_rejected", err.Error())
		default:
			return nil, httpserver.NewError(http.StatusServiceUnavailable, "fulfillment_unavailable", "fulfillment service is unavailable")
		}
	}

	if err := s.store.Transition(ctx, o.ID, o.Status, domain.Compensating,
		TransitionOpts{Reason: "cancelled_by_customer", CancelRequested: true}); err != nil {
		if errors.Is(err, ErrStaleTransition) {
			return nil, httpserver.Conflict("order_state_changed", "order was modified concurrently; retry")
		}
		return nil, err
	}
	if err := s.Compensate(ctx, o.ID); err != nil {
		s.log.WarnContext(ctx, "cancellation compensation incomplete, will retry", "order_id", o.ID, "error", err.Error())
	}
	return s.store.GetOrder(ctx, o.ID)
}
