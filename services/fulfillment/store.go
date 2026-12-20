package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/db"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
)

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
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

type Shipment struct {
	ID                   string     `json:"shipment_id"`
	OrderID              string     `json:"order_id"`
	CustomerID           string     `json:"customer_id"`
	Status               string     `json:"status"`
	ShippingMethod       string     `json:"shipping_method"`
	Carrier              *string    `json:"carrier,omitempty"`
	TrackingNumber       *string    `json:"tracking_number,omitempty"`
	Address              Address    `json:"address"`
	DeliveryInstructions *string    `json:"delivery_instructions,omitempty"`
	PackingSlip          string     `json:"-"`
	Attempts             int        `json:"attempts"`
	LastError            *string    `json:"last_error,omitempty"`
	Items                []Item     `json:"items"`
	CreatedAt            time.Time  `json:"created_at"`
	ShippedAt            *time.Time `json:"shipped_at,omitempty"`
}

var (
	ErrNotFound      = errors.New("shipment not found")
	ErrNotCancelable = errors.New("shipment is already being processed")
)

type Store struct {
	pool *pgxpool.Pool
}

// Create records a shipment for an order. It is idempotent per order.
func (s *Store) Create(ctx context.Context, sh *Shipment) (bool, error) {
	addr, err := json.Marshal(sh.Address)
	if err != nil {
		return false, errtrace.Wrap(err)
	}
	created := false
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `
			INSERT INTO shipments (order_id, customer_id, status, shipping_method, address, delivery_instructions, packing_slip)
			VALUES ($1, $2, 'PENDING', $3, $4::jsonb, $5, $6)
			ON CONFLICT (order_id) DO NOTHING
			RETURNING id::text`, sh.OrderID, sh.CustomerID, sh.ShippingMethod, string(addr), sh.DeliveryInstructions, sh.PackingSlip).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errtrace.Wrap(err)
		}
		for _, it := range sh.Items {
			if _, err := tx.Exec(ctx, `INSERT INTO shipment_items (shipment_id, sku, quantity) VALUES ($1, $2, $3)`,
				id, it.SKU, it.Quantity); err != nil {
				return errtrace.Wrap(err)
			}
		}
		created = true
		return nil
	})
	return created, err
}

const shipmentColumns = `id::text, order_id, customer_id, status, shipping_method, carrier, tracking_number, address,
	delivery_instructions, attempts, last_error, created_at, shipped_at`

func (s *Store) Get(ctx context.Context, orderID string) (*Shipment, error) {
	var sh Shipment
	var addr []byte
	err := s.pool.QueryRow(ctx, `SELECT `+shipmentColumns+` FROM shipments WHERE order_id = $1`, orderID).
		Scan(&sh.ID, &sh.OrderID, &sh.CustomerID, &sh.Status, &sh.ShippingMethod, &sh.Carrier, &sh.TrackingNumber,
			&addr, &sh.DeliveryInstructions, &sh.Attempts, &sh.LastError, &sh.CreatedAt, &sh.ShippedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	if err := json.Unmarshal(addr, &sh.Address); err != nil {
		return nil, errtrace.Wrap(err)
	}
	rows, err := s.pool.Query(ctx, `SELECT sku, quantity FROM shipment_items WHERE shipment_id = $1 ORDER BY sku`, sh.ID)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	sh.Items = []Item{}
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.SKU, &it.Quantity); err != nil {
			return nil, errtrace.Wrap(err)
		}
		sh.Items = append(sh.Items, it)
	}
	return &sh, errtrace.Wrap(rows.Err())
}

// Cancel stops a shipment that the warehouse has not started on.
func (s *Store) Cancel(ctx context.Context, orderID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE shipments SET status = 'CANCELLED', updated_at = now(), last_error = 'cancelled by order service'
		WHERE order_id = $1 AND status IN ('PENDING', 'ON_HOLD')`, orderID)
	if err != nil {
		return errtrace.Wrap(err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var status string
	err = s.pool.QueryRow(ctx, `SELECT status FROM shipments WHERE order_id = $1`, orderID).Scan(&status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return errtrace.Wrap(err)
	case status == "CANCELLED":
		return nil
	default:
		return ErrNotCancelable
	}
}

type claimedShipment struct {
	ID             string
	OrderID        string
	ShippingMethod string
	Country        string
	Attempts       int
}

// ClaimPending moves up to limit due shipments to PROCESSING. Shipments
// are only picked after pickDelay, which models warehouse pick time and
// leaves a window for cancellations.
func (s *Store) ClaimPending(ctx context.Context, pickDelay time.Duration, limit int) ([]claimedShipment, error) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE shipments SET status = 'PENDING', updated_at = now()
		WHERE status = 'PROCESSING' AND updated_at < now() - interval '2 minutes'`); err != nil {
		return nil, errtrace.Wrap(err)
	}
	rows, err := s.pool.Query(ctx, `
		UPDATE shipments SET status = 'PROCESSING', updated_at = now()
		WHERE id IN (
			SELECT id FROM shipments
			WHERE status = 'PENDING' AND next_attempt_at <= now() AND created_at < now() - $1 * interval '1 second'
			ORDER BY next_attempt_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED)
		RETURNING id::text, order_id, shipping_method, address->>'country', attempts`, pickDelay.Seconds(), limit)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	var out []claimedShipment
	for rows.Next() {
		var c claimedShipment
		if err := rows.Scan(&c.ID, &c.OrderID, &c.ShippingMethod, &c.Country, &c.Attempts); err != nil {
			return nil, errtrace.Wrap(err)
		}
		out = append(out, c)
	}
	return out, errtrace.Wrap(rows.Err())
}

func (s *Store) MarkShipped(ctx context.Context, id, carrier, tracking string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE shipments SET status = 'SHIPPED', carrier = $2, tracking_number = $3, shipped_at = now(),
			updated_at = now(), last_error = NULL
		WHERE id = $1 AND status = 'PROCESSING'`, id, carrier, tracking)
	return errtrace.Wrap(err)
}

func (s *Store) MarkCancelled(ctx context.Context, id, reason string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE shipments SET status = 'CANCELLED', last_error = $2, updated_at = now()
		WHERE id = $1 AND status = 'PROCESSING'`, id, reason)
	return errtrace.Wrap(err)
}

// Reschedule returns a shipment to PENDING with exponential backoff, or
// parks it ON_HOLD for manual review after too many attempts.
func (s *Store) Reschedule(ctx context.Context, id string, attempts, maxAttempts int, reason string) (bool, error) {
	backoff := time.Duration(5<<min(attempts, 6)) * time.Second
	status := "PENDING"
	if attempts+1 >= maxAttempts {
		status = "ON_HOLD"
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE shipments SET status = $2, attempts = attempts + 1, last_error = $3,
			next_attempt_at = now() + $4 * interval '1 second', updated_at = now()
		WHERE id = $1 AND status = 'PROCESSING'`, id, status, reason, backoff.Seconds())
	return status == "ON_HOLD", errtrace.Wrap(err)
}

func (s *Store) Unnotified(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT order_id FROM shipments WHERE status = 'SHIPPED' AND NOT order_notified
		ORDER BY shipped_at LIMIT $1`, limit)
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

func (s *Store) MarkNotified(ctx context.Context, orderID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE shipments SET order_notified = true, updated_at = now() WHERE order_id = $1`, orderID)
	return errtrace.Wrap(err)
}
