package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/db"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
)

const (
	StatusActive    = "ACTIVE"
	StatusCommitted = "COMMITTED"
	StatusReleased  = "RELEASED"
	StatusExpired   = "EXPIRED"
)

type Product struct {
	SKU          string `json:"sku"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	PriceCents   int    `json:"price_cents"`
	Available    int    `json:"available"`
	UnitsSold7d  int    `json:"units_sold_7d"`
	UnitsSold30d int    `json:"units_sold_30d"`
}

type ItemRequest struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

type ReservedItem struct {
	SKU            string `json:"sku"`
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int    `json:"unit_price_cents"`
}

type Reservation struct {
	ID         string         `json:"reservation_id"`
	OrderID    string         `json:"order_id"`
	Status     string         `json:"status"`
	ExpiresAt  time.Time      `json:"expires_at"`
	Items      []ReservedItem `json:"items"`
	TotalCents int64          `json:"total_cents"`
}

// InsufficientStockError reports the first line that cannot be satisfied.
type InsufficientStockError struct {
	SKU       string `json:"sku"`
	Requested int    `json:"requested"`
	Available int    `json:"available"`
}

func (e *InsufficientStockError) Error() string {
	return fmt.Sprintf("insufficient stock for %s: requested %d, available %d", e.SKU, e.Requested, e.Available)
}

type UnknownSKUError struct{ SKUs []string }

func (e *UnknownSKUError) Error() string { return fmt.Sprintf("unknown sku(s): %v", e.SKUs) }

var (
	ErrNotFound       = errors.New("reservation not found")
	ErrAlreadyClosed  = errors.New("reservation already released")
	ErrNotCommittable = errors.New("reservation cannot be committed")
)

type Store struct {
	pool *pgxpool.Pool
	log  *slog.Logger
}

func (s *Store) ListProducts(ctx context.Context, category string, limit, offset int) ([]Product, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT sku, name, category, price_cents, available
		FROM products
		WHERE ($1 = '' OR category = $1)
		ORDER BY id
		LIMIT $2 OFFSET $3`, category, limit, offset)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	products := []Product{}
	for rows.Next() {
		var p Product
		if err := rows.Scan(&p.SKU, &p.Name, &p.Category, &p.PriceCents, &p.Available); err != nil {
			return nil, errtrace.Wrap(err)
		}
		products = append(products, p)
	}
	if err := rows.Err(); err != nil {
		return nil, errtrace.Wrap(err)
	}
	for i := range products {
		week, err := s.unitsSoldSince(ctx, products[i].SKU, 7*24*time.Hour)
		if err != nil {
			return nil, err
		}
		month, err := s.unitsSoldSince(ctx, products[i].SKU, 30*24*time.Hour)
		if err != nil {
			return nil, err
		}
		products[i].UnitsSold7d, products[i].UnitsSold30d = week, month
	}
	return products, nil
}

// unitsSoldSince sums committed (shipped) units of a product over a window.
func (s *Store) unitsSoldSince(ctx context.Context, sku string, window time.Duration) (int, error) {
	var sold int
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(ri.quantity), 0)
		FROM reservation_items ri
		JOIN reservations r ON r.id = ri.reservation_id
		JOIN products p ON p.id = ri.product_id
		WHERE p.sku = $1
		  AND r.status = 'COMMITTED'
		  AND r.created_at > now() - $2 * interval '1 second'`, sku, window.Seconds()).Scan(&sold)
	return sold, errtrace.Wrap(err)
}

func (s *Store) GetProduct(ctx context.Context, sku string) (*Product, error) {
	var p Product
	err := s.pool.QueryRow(ctx, `
		SELECT sku, name, category, price_cents, available FROM products WHERE sku = $1`, sku).
		Scan(&p.SKU, &p.Name, &p.Category, &p.PriceCents, &p.Available)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	return &p, nil
}

// Reserve atomically reserves every line of an order or nothing. Product
// rows are locked in primary-key order so concurrent multi-item
// reservations cannot deadlock, and the CHECK (available >= 0) constraint
// backs up the explicit availability check. Reserving the same order twice
// returns the existing reservation.
func (s *Store) Reserve(ctx context.Context, orderID string, items []ItemRequest, ttl time.Duration) (*Reservation, bool, error) {
	if existing, err := s.GetReservation(ctx, orderID); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}

	qty := make(map[string]int, len(items))
	skus := make([]string, 0, len(items))
	for _, it := range items {
		if _, seen := qty[it.SKU]; !seen {
			skus = append(skus, it.SKU)
		}
		qty[it.SKU] += it.Quantity
	}

	var duplicate bool
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, sku, price_cents, available
			FROM products
			WHERE sku = ANY($1)
			ORDER BY id
			FOR UPDATE`, skus)
		if err != nil {
			return errtrace.Wrap(err)
		}
		type locked struct {
			id        int64
			sku       string
			price     int
			available int
		}
		var products []locked
		for rows.Next() {
			var p locked
			if err := rows.Scan(&p.id, &p.sku, &p.price, &p.available); err != nil {
				rows.Close()
				return errtrace.Wrap(err)
			}
			products = append(products, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return errtrace.Wrap(err)
		}

		if len(products) != len(skus) {
			found := map[string]bool{}
			for _, p := range products {
				found[p.sku] = true
			}
			var missing []string
			for _, sku := range skus {
				if !found[sku] {
					missing = append(missing, sku)
				}
			}
			sort.Strings(missing)
			return &UnknownSKUError{SKUs: missing}
		}
		for _, p := range products {
			if p.available < qty[p.sku] {
				return &InsufficientStockError{SKU: p.sku, Requested: qty[p.sku], Available: p.available}
			}
		}

		var reservationID string
		err = tx.QueryRow(ctx, `
			INSERT INTO reservations (order_id, status, expires_at)
			VALUES ($1, 'ACTIVE', now() + $2::interval)
			ON CONFLICT (order_id) DO NOTHING
			RETURNING id::text`, orderID, fmt.Sprintf("%d seconds", int(ttl.Seconds()))).Scan(&reservationID)
		if errors.Is(err, pgx.ErrNoRows) {
			duplicate = true
			return errDuplicate
		}
		if err != nil {
			return errtrace.Wrap(err)
		}

		for _, p := range products {
			q := qty[p.sku]
			if _, err := tx.Exec(ctx, `
				UPDATE products
				SET available = available - $2, reserved = reserved + $2, updated_at = now()
				WHERE id = $1`, p.id, q); err != nil {
				return errtrace.Wrap(err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO reservation_items (reservation_id, product_id, quantity, unit_price_cents)
				VALUES ($1, $2, $3, $4)`, reservationID, p.id, q, p.price); err != nil {
				return errtrace.Wrap(err)
			}
		}
		return nil
	})
	if duplicate {
		r, err := s.GetReservation(ctx, orderID)
		return r, false, err
	}
	if err != nil {
		return nil, false, err
	}
	r, err := s.GetReservation(ctx, orderID)
	return r, true, err
}

var errDuplicate = errors.New("concurrent reservation for the same order")

func (s *Store) GetReservation(ctx context.Context, orderID string) (*Reservation, error) {
	r := &Reservation{OrderID: orderID, Items: []ReservedItem{}}
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, status, expires_at FROM reservations WHERE order_id = $1`, orderID).
		Scan(&r.ID, &r.Status, &r.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.sku, p.name, ri.quantity, ri.unit_price_cents
		FROM reservation_items ri
		JOIN products p ON p.id = ri.product_id
		WHERE ri.reservation_id = $1
		ORDER BY p.sku`, r.ID)
	if err != nil {
		return nil, errtrace.Wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var it ReservedItem
		if err := rows.Scan(&it.SKU, &it.Name, &it.Quantity, &it.UnitPriceCents); err != nil {
			return nil, errtrace.Wrap(err)
		}
		r.TotalCents += int64(it.Quantity) * int64(it.UnitPriceCents)
		r.Items = append(r.Items, it)
	}
	return r, errtrace.Wrap(rows.Err())
}

// Release returns reserved (or committed, for cancellations) stock. It is
// idempotent. Releasing an order that has no reservation yet records a
// RELEASED tombstone so that a late-arriving reserve call cannot take stock
// for an order that has already been abandoned.
func (s *Store) Release(ctx context.Context, orderID, reason string) (*Reservation, error) {
	for attempt := 0; attempt < 2; attempt++ {
		var done bool
		err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
			var id, status string
			err := tx.QueryRow(ctx, `
				SELECT id::text, status FROM reservations WHERE order_id = $1 FOR UPDATE`, orderID).Scan(&id, &status)
			if errors.Is(err, pgx.ErrNoRows) {
				tag, err := tx.Exec(ctx, `
					INSERT INTO reservations (order_id, status, expires_at)
					VALUES ($1, 'RELEASED', now())
					ON CONFLICT (order_id) DO NOTHING`, orderID)
				if err != nil {
					return errtrace.Wrap(err)
				}
				done = tag.RowsAffected() == 1
				return nil
			}
			if err != nil {
				return errtrace.Wrap(err)
			}
			done = true
			return s.releaseLocked(ctx, tx, id, status, StatusReleased)
		})
		if err != nil {
			return nil, err
		}
		if done {
			s.log.InfoContext(ctx, "reservation released", "order_id", orderID, "reason", reason)
			return s.GetReservation(ctx, orderID)
		}
	}
	return nil, errtrace.Errorf("release %s: reservation row contended", orderID)
}

// releaseLocked restores stock for a reservation whose row is locked by tx.
func (s *Store) releaseLocked(ctx context.Context, tx pgx.Tx, reservationID, status, newStatus string) error {
	var stockSQL string
	switch status {
	case StatusActive:
		stockSQL = `UPDATE products p SET available = p.available + ri.quantity, reserved = p.reserved - ri.quantity, updated_at = now()
			FROM reservation_items ri WHERE ri.reservation_id = $1 AND p.id = ri.product_id`
	case StatusCommitted:
		stockSQL = `UPDATE products p SET available = p.available + ri.quantity, updated_at = now()
			FROM reservation_items ri WHERE ri.reservation_id = $1 AND p.id = ri.product_id`
	default:
		return nil
	}
	if _, err := tx.Exec(ctx, stockSQL, reservationID); err != nil {
		return errtrace.Wrap(err)
	}
	_, err := tx.Exec(ctx, `UPDATE reservations SET status = $2, updated_at = now() WHERE id = $1`, reservationID, newStatus)
	return errtrace.Wrap(err)
}

// Commit converts a reservation into a permanent stock deduction once the
// order is confirmed.
func (s *Store) Commit(ctx context.Context, orderID string) (*Reservation, error) {
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var id, status string
		err := tx.QueryRow(ctx, `
			SELECT id::text, status FROM reservations WHERE order_id = $1 FOR UPDATE`, orderID).Scan(&id, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return errtrace.Wrap(err)
		}
		switch status {
		case StatusCommitted:
			return nil
		case StatusReleased, StatusExpired:
			return ErrAlreadyClosed
		case StatusActive:
		default:
			return ErrNotCommittable
		}
		if _, err := tx.Exec(ctx, `
			UPDATE products p SET reserved = p.reserved - ri.quantity, updated_at = now()
			FROM reservation_items ri WHERE ri.reservation_id = $1 AND p.id = ri.product_id`, id); err != nil {
			return errtrace.Wrap(err)
		}
		_, err = tx.Exec(ctx, `UPDATE reservations SET status = 'COMMITTED', updated_at = now() WHERE id = $1`, id)
		return errtrace.Wrap(err)
	})
	if err != nil {
		return nil, err
	}
	return s.GetReservation(ctx, orderID)
}

// ExpireReservations releases ACTIVE reservations past their expiry. This
// guarantees stock comes back even if the order service never compensates.
func (s *Store) ExpireReservations(ctx context.Context) error {
	var expired []string
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, order_id FROM reservations
			WHERE status = 'ACTIVE' AND expires_at < now()
			ORDER BY expires_at
			LIMIT 100
			FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return errtrace.Wrap(err)
		}
		type row struct{ id, orderID string }
		var due []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.orderID); err != nil {
				rows.Close()
				return errtrace.Wrap(err)
			}
			due = append(due, r)
		}
		rows.Close()
		for _, r := range due {
			if err := s.releaseLocked(ctx, tx, r.id, StatusActive, StatusExpired); err != nil {
				return err
			}
			expired = append(expired, r.orderID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, orderID := range expired {
		s.log.WarnContext(ctx, "reservation expired", "order_id", orderID)
	}
	return nil
}

// Replenish simulates supplier receipts for products below their reorder
// point.
func (s *Store) Replenish(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `
		UPDATE products SET available = available + reorder_quantity, updated_at = now()
		WHERE reorder_quantity > 0 AND available < reorder_point
		RETURNING sku, available`)
	if err != nil {
		return errtrace.Wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var sku string
		var available int
		if err := rows.Scan(&sku, &available); err != nil {
			return errtrace.Wrap(err)
		}
		s.log.InfoContext(ctx, "stock replenished", "sku", sku, "available", available)
	}
	return errtrace.Wrap(rows.Err())
}
