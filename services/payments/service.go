package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpx"
)

const (
	StatusAuthorized = "AUTHORIZED"
	StatusDeclined   = "DECLINED"
	StatusCapturing  = "CAPTURING"
	StatusCaptured   = "CAPTURED"
	StatusVoided     = "VOIDED"
)

type Payment struct {
	ID             string     `json:"payment_id"`
	OrderID        string     `json:"order_id"`
	CustomerID     *string    `json:"customer_id,omitempty"`
	Status         string     `json:"status"`
	AmountCents    int64      `json:"amount_cents"`
	Currency       string     `json:"currency"`
	ProviderAuthID *string    `json:"provider_auth_id,omitempty"`
	DeclineCode    *string    `json:"decline_code,omitempty"`
	AuthorizedAt   *time.Time `json:"authorized_at,omitempty"`
	CapturedAt     *time.Time `json:"captured_at,omitempty"`
	VoidedAt       *time.Time `json:"voided_at,omitempty"`
}

const paymentColumns = `id::text, order_id, customer_id, status, amount_cents, currency, provider_auth_id,
	decline_code, authorized_at, captured_at, voided_at`

func scanPayment(row pgx.Row) (*Payment, error) {
	var p Payment
	err := row.Scan(&p.ID, &p.OrderID, &p.CustomerID, &p.Status, &p.AmountCents, &p.Currency,
		&p.ProviderAuthID, &p.DeclineCode, &p.AuthorizedAt, &p.CapturedAt, &p.VoidedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	return &p, nil
}

type Service struct {
	pool       *pgxpool.Pool
	provider   *httpx.Client
	log        *slog.Logger
	staleAfter time.Duration
}

func (s *Service) GetPayment(ctx context.Context, orderID string) (*Payment, error) {
	return scanPayment(s.pool.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments WHERE order_id = $1`, orderID))
}

type AuthorizeRequest struct {
	OrderID       string `json:"order_id"`
	CustomerID    string `json:"customer_id"`
	AmountCents   int64  `json:"amount_cents"`
	Currency      string `json:"currency"`
	PaymentMethod string `json:"payment_method"`
}

type providerAuth struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	DeclineCode string `json:"decline_code"`
}

func jsonBody(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// providerFailure maps a failed provider call to a retryable API error.
func providerFailure(err error, resp *httpx.Response) error {
	if err != nil {
		if httpx.IsTimeout(err) {
			return httpserver.NewError(http.StatusGatewayTimeout, "provider_timeout", "payment provider timed out")
		}
		return httpserver.NewError(http.StatusBadGateway, "provider_unavailable", "payment provider unreachable: "+err.Error())
	}
	return httpserver.NewError(http.StatusBadGateway, "provider_error",
		fmt.Sprintf("payment provider returned status %d", resp.Status))
}

func (s *Service) Authorize(ctx context.Context, key string, req AuthorizeRequest, hash string) (*opResult, error) {
	return s.runOnce(ctx, req.OrderID, "authorize", key, hash, func(ctx context.Context) (int, []byte, error) {
		started := time.Now()
		resp, err := s.provider.Do(ctx, http.MethodPost, "/v1/authorizations", map[string]any{
			"reference":      req.OrderID,
			"amount_cents":   req.AmountCents,
			"currency":       req.Currency,
			"payment_method": req.PaymentMethod,
		}, httpx.Idempotent(), httpx.WithHeader("Idempotency-Key", "auth:"+req.OrderID))
		providerStatus := 0
		if resp != nil {
			providerStatus = resp.Status
		}
		s.log.InfoContext(ctx, "provider authorization call finished",
			"order_id", req.OrderID, "provider_status", providerStatus,
			"provider_latency_ms", time.Since(started).Milliseconds())
		if err != nil || resp.Status >= 500 {
			return 0, nil, providerFailure(err, resp)
		}
		if !resp.OK() {
			return 0, nil, errtrace.Errorf("provider rejected authorization request: status %d: %s", resp.Status, resp.Body)
		}
		var auth providerAuth
		if err := resp.Decode(&auth); err != nil {
			return 0, nil, errtrace.Wrap(err)
		}

		status := StatusAuthorized
		var declineCode *string
		if auth.Status == "declined" {
			status = StatusDeclined
			declineCode = &auth.DeclineCode
		}
		p, err := scanPayment(s.pool.QueryRow(ctx, `
			INSERT INTO payments (order_id, customer_id, amount_cents, currency, status, provider_auth_id, decline_code, authorized_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $5 = 'AUTHORIZED' THEN now() END)
			ON CONFLICT (order_id) DO NOTHING
			RETURNING `+paymentColumns,
			req.OrderID, req.CustomerID, req.AmountCents, req.Currency, status, auth.ID, declineCode))
		if err != nil {
			return 0, nil, err
		}
		if p == nil {
			return s.resolveAuthorizeConflict(ctx, req.OrderID, auth)
		}
		if p.Status == StatusDeclined {
			s.log.InfoContext(ctx, "payment declined", "order_id", req.OrderID, "decline_code", auth.DeclineCode)
			return http.StatusPaymentRequired, httpserver.ErrorBody(
				httpserver.NewError(http.StatusPaymentRequired, "payment_declined", "payment was declined: "+auth.DeclineCode).WithDetails(p)), nil
		}
		s.log.InfoContext(ctx, "payment authorized", "order_id", req.OrderID, "amount_cents", req.AmountCents)
		return http.StatusCreated, jsonBody(p), nil
	})
}

// resolveAuthorizeConflict handles an authorization whose payment row
// already exists: either a previous attempt recorded it (replay it) or the
// order was voided before the authorization landed (release the hold).
func (s *Service) resolveAuthorizeConflict(ctx context.Context, orderID string, auth providerAuth) (int, []byte, error) {
	existing, err := s.GetPayment(ctx, orderID)
	if err != nil {
		return 0, nil, err
	}
	if existing == nil {
		return 0, nil, errtrace.Errorf("payment for order %s vanished during authorization", orderID)
	}
	if existing.Status == StatusVoided && existing.AuthorizedAt == nil {
		if auth.Status == "approved" {
			if resp, err := s.provider.Do(ctx, http.MethodPost, "/v1/authorizations/"+auth.ID+"/void", nil, httpx.Idempotent()); err != nil || !resp.OK() {
				s.log.ErrorContext(ctx, "failed to void late authorization", "order_id", orderID, "provider_auth_id", auth.ID)
			}
		}
		return http.StatusConflict, httpserver.ErrorBody(
			httpserver.Conflict("order_voided", "order was voided before authorization completed")), nil
	}
	if existing.Status == StatusDeclined {
		return http.StatusPaymentRequired, httpserver.ErrorBody(
			httpserver.NewError(http.StatusPaymentRequired, "payment_declined", "payment was declined").WithDetails(existing)), nil
	}
	return http.StatusCreated, jsonBody(existing), nil
}

// Capture settles an authorized payment. The AUTHORIZED -> CAPTURING
// transition is a single conditional update, so only one caller can ever
// reach the provider, and the (order_id, 'capture') uniqueness on
// payment_operations prevents a second capture record.
func (s *Service) Capture(ctx context.Context, orderID, key string) (*opResult, error) {
	return s.runOnce(ctx, orderID, "capture", key, "capture:"+orderID, func(ctx context.Context) (int, []byte, error) {
		var authID string
		err := s.pool.QueryRow(ctx, `
			UPDATE payments SET status = 'CAPTURING', updated_at = now()
			WHERE order_id = $1 AND status = 'AUTHORIZED'
			RETURNING provider_auth_id`, orderID).Scan(&authID)
		if errors.Is(err, pgx.ErrNoRows) {
			p, err := s.GetPayment(ctx, orderID)
			switch {
			case err != nil:
				return 0, nil, err
			case p == nil:
				return 0, nil, httpserver.NotFound("payment_not_found", "no payment for that order")
			case p.Status == StatusCaptured:
				return http.StatusOK, jsonBody(p), nil
			case p.Status == StatusCapturing && p.ProviderAuthID != nil:
				authID = *p.ProviderAuthID // resuming an interrupted capture
			default:
				return http.StatusConflict, httpserver.ErrorBody(
					httpserver.Conflict("invalid_state", "payment is "+p.Status+" and cannot be captured")), nil
			}
		} else if err != nil {
			return 0, nil, errtrace.Wrap(err)
		}

		resp, err := s.provider.Do(ctx, http.MethodPost, "/v1/authorizations/"+authID+"/capture", nil,
			httpx.Idempotent(), httpx.WithHeader("Idempotency-Key", "capture:"+orderID))
		if err != nil || resp.Status >= 500 {
			s.revertStatus(ctx, orderID, StatusCapturing, StatusAuthorized)
			return 0, nil, providerFailure(err, resp)
		}
		if !resp.OK() {
			s.revertStatus(ctx, orderID, StatusCapturing, StatusAuthorized)
			return http.StatusConflict, httpserver.ErrorBody(
				httpserver.Conflict("provider_rejected", fmt.Sprintf("provider refused capture: %s", resp.Body))), nil
		}
		p, err := scanPayment(s.pool.QueryRow(ctx, `
			UPDATE payments SET status = 'CAPTURED', captured_at = now(), updated_at = now()
			WHERE order_id = $1 AND status = 'CAPTURING'
			RETURNING `+paymentColumns, orderID))
		if err != nil {
			return 0, nil, err
		}
		if p == nil {
			return 0, nil, errtrace.Errorf("payment for order %s left CAPTURING state unexpectedly", orderID)
		}
		s.log.InfoContext(ctx, "payment captured", "order_id", orderID, "amount_cents", p.AmountCents)
		return http.StatusOK, jsonBody(p), nil
	})
}

// Void cancels an authorization. Voiding an order with no payment records a
// VOIDED tombstone so that an in-flight authorization is rolled back when it
// lands.
func (s *Service) Void(ctx context.Context, orderID, key string) (*opResult, error) {
	return s.runOnce(ctx, orderID, "void", key, "void:"+orderID, func(ctx context.Context) (int, []byte, error) {
		for attempt := 0; attempt < 3; attempt++ {
			var authID string
			err := s.pool.QueryRow(ctx, `
				UPDATE payments SET status = 'VOIDED', voided_at = now(), updated_at = now()
				WHERE order_id = $1 AND status = 'AUTHORIZED'
				RETURNING provider_auth_id`, orderID).Scan(&authID)
			if err == nil {
				resp, err := s.provider.Do(ctx, http.MethodPost, "/v1/authorizations/"+authID+"/void", nil, httpx.Idempotent())
				if err != nil || resp.Status >= 500 {
					s.revertStatus(ctx, orderID, StatusVoided, StatusAuthorized)
					return 0, nil, providerFailure(err, resp)
				}
				p, err := s.GetPayment(ctx, orderID)
				if err != nil {
					return 0, nil, err
				}
				s.log.InfoContext(ctx, "payment voided", "order_id", orderID)
				return http.StatusOK, jsonBody(p), nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return 0, nil, errtrace.Wrap(err)
			}

			p, err := s.GetPayment(ctx, orderID)
			if err != nil {
				return 0, nil, err
			}
			if p == nil {
				tomb, err := scanPayment(s.pool.QueryRow(ctx, `
					INSERT INTO payments (order_id, amount_cents, currency, status, voided_at)
					VALUES ($1, 0, 'USD', 'VOIDED', now())
					ON CONFLICT (order_id) DO NOTHING
					RETURNING `+paymentColumns, orderID))
				if err != nil {
					return 0, nil, err
				}
				if tomb == nil {
					continue // an authorization landed concurrently; re-evaluate
				}
				return http.StatusOK, jsonBody(tomb), nil
			}
			switch p.Status {
			case StatusVoided, StatusDeclined:
				return http.StatusOK, jsonBody(p), nil
			case StatusCapturing, StatusCaptured:
				return http.StatusConflict, httpserver.ErrorBody(
					httpserver.Conflict("already_captured", "payment has been captured and cannot be voided")), nil
			}
		}
		return 0, nil, errtrace.Errorf("void %s: payment row contended", orderID)
	})
}

func (s *Service) revertStatus(ctx context.Context, orderID, from, to string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := s.pool.Exec(ctx, `
		UPDATE payments SET status = $3, updated_at = now(),
			voided_at = CASE WHEN $3 = 'AUTHORIZED' THEN NULL ELSE voided_at END
		WHERE order_id = $1 AND status = $2`, orderID, from, to); err != nil {
		s.log.ErrorContext(ctx, "failed to revert payment status", "order_id", orderID, "error", err.Error())
	}
}
