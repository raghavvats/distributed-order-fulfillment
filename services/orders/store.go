package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/db"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
	"github.com/raghavvats/distributed-order-fulfillment/services/orders/internal/domain"
)

var orderTransitions = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "order_state_transitions_total",
	Help: "Order lifecycle transitions, by target status.",
}, []string{"service", "to"})

type Address struct {
	Name       string  `json:"name"`
	Line1      string  `json:"line1"`
	Line2      *string `json:"line2,omitempty"`
	City       string  `json:"city"`
	Region     string  `json:"region,omitempty"`
	PostalCode string  `json:"postal_code"`
	Country    string  `json:"country"`
}

type Item struct {
	SKU            string `json:"sku"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents *int   `json:"unit_price_cents,omitempty"`
}

type Order struct {
	ID                   string        `json:"id"`
	CustomerID           string        `json:"customer_id"`
	Status               domain.Status `json:"status"`
	Currency             string        `json:"currency"`
	TotalCents           *int64        `json:"total_cents,omitempty"`
	ItemCount            int           `json:"item_count"`
	Items                []Item        `json:"items"`
	PaymentMethod        string        `json:"-"`
	ShippingMethod       string        `json:"shipping_method"`
	ShippingAddress      Address       `json:"shipping_address"`
	DeliveryInstructions *string       `json:"delivery_instructions,omitempty"`
	FailureReason        *string       `json:"failure_reason,omitempty"`
	CreatedAt            time.Time     `json:"created_at"`
	UpdatedAt            time.Time     `json:"updated_at"`

	CancelRequested      bool       `json:"-"`
	PaymentAttempted     bool       `json:"-"`
	PaymentAuthorizedAt  *time.Time `json:"-"`
	ReservationCommitted bool       `json:"-"`
	InventoryReleased    bool       `json:"-"`
	PaymentVoided        bool       `json:"-"`
}

var (
	ErrOrderNotFound   = errors.New("order not found")
	ErrStaleTransition = errors.New("order status changed concurrently")
)

type Store struct {
	pool *pgxpool.Pool
}

func (s *Store) CustomerExists(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM customers WHERE id = $1)`, id).Scan(&ok)
	return ok, errtrace.Wrap(err)
}

// CreateOrder inserts a PENDING order and binds it to its idempotency key.
func (s *Store) CreateOrder(ctx context.Context, o *Order, idemKey string) error {
	addr, err := json.Marshal(o.ShippingAddress)
	if err != nil {
		return errtrace.Wrap(err)
	}
	return db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO orders (id, customer_id, status, currency, payment_method, shipping_method,
			                    shipping_address, delivery_instructions)
			VALUES ($1, $2, 'PENDING', $3, $4, $5, $6::jsonb, $7)
			RETURNING created_at, updated_at`,
			o.ID, o.CustomerID, o.Currency, o.PaymentMethod, o.ShippingMethod, string(addr), o.DeliveryInstructions).
			Scan(&o.CreatedAt, &o.UpdatedAt)
		if err != nil {
			return errtrace.Wrap(err)
		}
		for _, it := range o.Items {
			if _, err := tx.Exec(ctx, `INSERT INTO order_items (order_id, sku, quantity) VALUES ($1, $2, $3)`,
				o.ID, it.SKU, it.Quantity); err != nil {
				return errtrace.Wrap(err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, to_status, reason) VALUES ($1, 'PENDING', 'order_submitted')`, o.ID); err != nil {
			return errtrace.Wrap(err)
		}
		if idemKey != "" {
			if _, err := tx.Exec(ctx, `UPDATE idempotency_keys SET order_id = $2, updated_at = now() WHERE key = $1`, idemKey, o.ID); err != nil {
				return errtrace.Wrap(err)
			}
		}
		o.Status = domain.Pending
		return nil
	})
}

const orderColumns = `id::text, customer_id, status, currency, total_cents, payment_method, shipping_method,
	shipping_address, delivery_instructions, failure_reason, created_at, updated_at, cancel_requested,
	payment_attempted, payment_authorized_at, reservation_committed, inventory_released, payment_voided`

func scanOrder(row pgx.Row) (*Order, error) {
	var o Order
	var addr []byte
	err := row.Scan(&o.ID, &o.CustomerID, &o.Status, &o.Currency, &o.TotalCents, &o.PaymentMethod, &o.ShippingMethod,
		&addr, &o.DeliveryInstructions, &o.FailureReason, &o.CreatedAt, &o.UpdatedAt, &o.CancelRequested,
		&o.PaymentAttempted, &o.PaymentAuthorizedAt, &o.ReservationCommitted, &o.InventoryReleased, &o.PaymentVoided)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(addr, &o.ShippingAddress); err != nil {
		return nil, errtrace.Wrap(err)
	}
	return &o, nil
}

func (s *Store) GetOrder(ctx context.Context, id string) (*Order, error) {
	o, err := scanOrder(s.pool.QueryRow(ctx, `SELECT `+orderColumns+` FROM orders WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	if err := s.loadItems(ctx, []*Order{o}); err != nil {
		return nil, err
	}
	return o, nil
}

func (s *Store) ListOrders(ctx context.Context, customerID string, limit int) ([]*Order, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+orderColumns+` FROM orders WHERE customer_id = $1 ORDER BY created_at DESC LIMIT $2`, customerID, limit)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	orders := []*Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, errtrace.Wrap(err)
		}
		orders = append(orders, o)
	}
	if err := rows.Err(); err != nil {
		return nil, errtrace.Wrap(err)
	}
	return orders, s.loadItems(ctx, orders)
}

func (s *Store) loadItems(ctx context.Context, orders []*Order) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]string, len(orders))
	byID := make(map[string]*Order, len(orders))
	for i, o := range orders {
		ids[i] = o.ID
		byID[o.ID] = o
		o.Items = []Item{}
	}
	rows, err := s.pool.Query(ctx, `
		SELECT order_id::text, sku, quantity, unit_price_cents
		FROM order_items WHERE order_id = ANY($1::uuid[]) ORDER BY order_id, sku`, ids)
	if err != nil {
		return errtrace.Wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID string
		var it Item
		if err := rows.Scan(&orderID, &it.SKU, &it.Quantity, &it.UnitPriceCents); err != nil {
			return errtrace.Wrap(err)
		}
		byID[orderID].Items = append(byID[orderID].Items, it)
		byID[orderID].ItemCount += it.Quantity
	}
	return errtrace.Wrap(rows.Err())
}

type TransitionOpts struct {
	Reason          string
	CancelRequested bool
	TotalCents      *int64
	UnitPrices      map[string]int
}

// Transition moves an order from one status to another with an optimistic
// check on the current status, recording an audit event. ErrStaleTransition
// means another actor moved the order first.
func (s *Store) Transition(ctx context.Context, id string, from, to domain.Status, opts TransitionOpts) error {
	if err := domain.Validate(from, to); err != nil {
		return errtrace.Wrap(err)
	}
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var reason *string
		if opts.Reason != "" && (to == domain.Compensating || to == domain.Failed) {
			reason = &opts.Reason
		}
		tag, err := tx.Exec(ctx, `
			UPDATE orders SET
				status = $3,
				updated_at = now(),
				failure_reason = COALESCE($4, failure_reason),
				cancel_requested = cancel_requested OR $5,
				total_cents = COALESCE($6, total_cents),
				payment_authorized_at = CASE WHEN $3 = 'PAYMENT_AUTHORIZED' THEN now() ELSE payment_authorized_at END,
				next_retry_at = CASE WHEN $3 = 'COMPENSATING' THEN now() + interval '20 seconds' END
			WHERE id = $1 AND status = $2`,
			id, string(from), string(to), reason, opts.CancelRequested, opts.TotalCents)
		if err != nil {
			return errtrace.Wrap(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrStaleTransition
		}
		for sku, price := range opts.UnitPrices {
			if _, err := tx.Exec(ctx, `UPDATE order_items SET unit_price_cents = $3 WHERE order_id = $1 AND sku = $2`,
				id, sku, price); err != nil {
				return errtrace.Wrap(err)
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO order_events (order_id, from_status, to_status, reason) VALUES ($1, $2, $3, NULLIF($4, ''))`,
			id, string(from), string(to), opts.Reason)
		return errtrace.Wrap(err)
	})
	if err == nil {
		orderTransitions.WithLabelValues("orders", string(to)).Inc()
	}
	return err
}

// Flags tracked per order so that compensation and finalisation steps are
// each performed once.
const (
	FlagPaymentAttempted     = "payment_attempted"
	FlagReservationCommitted = "reservation_committed"
	FlagInventoryReleased    = "inventory_released"
	FlagPaymentVoided        = "payment_voided"
)

func (s *Store) SetFlag(ctx context.Context, id, flag string) error {
	var sql string
	switch flag {
	case FlagPaymentAttempted, FlagReservationCommitted, FlagInventoryReleased, FlagPaymentVoided:
		sql = `UPDATE orders SET ` + flag + ` = true WHERE id = $1`
	default:
		return errtrace.Errorf("unknown order flag %q", flag)
	}
	_, err := s.pool.Exec(ctx, sql, id)
	return errtrace.Wrap(err)
}

// ClaimForRecovery leases up to limit orders in the given statuses that
// have not been updated for olderThan. Leased orders are skipped by other
// sweeps until the lease expires.
func (s *Store) ClaimForRecovery(ctx context.Context, statuses []domain.Status, olderThan, lease time.Duration, limit int) ([]string, error) {
	sts := make([]string, len(statuses))
	for i, st := range statuses {
		sts[i] = string(st)
	}
	rows, err := s.pool.Query(ctx, `
		UPDATE orders SET next_retry_at = now() + $3 * interval '1 second'
		WHERE id IN (
			SELECT id FROM orders
			WHERE status = ANY($1)
			  AND updated_at < now() - $2 * interval '1 second'
			  AND (next_retry_at IS NULL OR next_retry_at <= now())
			ORDER BY updated_at
			LIMIT $4
			FOR UPDATE SKIP LOCKED)
		RETURNING id::text`, sts, olderThan.Seconds(), lease.Seconds(), limit)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errtrace.Wrap(err)
		}
		ids = append(ids, id)
	}
	return ids, errtrace.Wrap(rows.Err())
}

// Idempotency keys.

type ClaimState int

const (
	ClaimNew ClaimState = iota
	ClaimCompleted
	ClaimInProgress
	ClaimMismatch
)

type KeyClaim struct {
	State          ClaimState
	OrderID        string
	ResponseStatus int
	ResponseBody   []byte
	Stale          bool
}

// ClaimKey registers an idempotency key for a new submission or reports
// what happened to an earlier submission with the same key.
func (s *Store) ClaimKey(ctx context.Context, key, customerID, hash string, staleAfter time.Duration) (*KeyClaim, error) {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO idempotency_keys (key, customer_id, request_hash, state)
		VALUES ($1, $2, $3, 'IN_PROGRESS')
		ON CONFLICT (key) DO NOTHING`, key, customerID, hash)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	if tag.RowsAffected() == 1 {
		return &KeyClaim{State: ClaimNew}, nil
	}

	var (
		existingCustomer, existingHash, state string
		orderID                               *string
		status                                *int
		body                                  []byte
		updatedAt                             time.Time
	)
	err = s.pool.QueryRow(ctx, `
		SELECT customer_id, request_hash, state, order_id::text, response_status, response_body, updated_at
		FROM idempotency_keys WHERE key = $1`, key).
		Scan(&existingCustomer, &existingHash, &state, &orderID, &status, &body, &updatedAt)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	c := &KeyClaim{}
	if orderID != nil {
		c.OrderID = *orderID
	}
	switch {
	case existingCustomer != customerID || existingHash != hash:
		c.State = ClaimMismatch
	case state == "COMPLETED":
		c.State, c.ResponseStatus, c.ResponseBody = ClaimCompleted, *status, body
	default:
		c.State = ClaimInProgress
		c.Stale = time.Since(updatedAt) > staleAfter
	}
	return c, nil
}

func (s *Store) CompleteKey(ctx context.Context, key string, status int, body []byte) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE idempotency_keys
		SET state = 'COMPLETED', response_status = $2, response_body = $3::jsonb, updated_at = now()
		WHERE key = $1`, key, status, string(body))
	return errtrace.Wrap(err)
}

func (s *Store) ReleaseKey(ctx context.Context, key string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE key = $1 AND state = 'IN_PROGRESS' AND order_id IS NULL`, key)
	return errtrace.Wrap(err)
}
