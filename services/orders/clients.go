package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpx"
)

// DownstreamError is a failed call to another service. Transient errors
// (timeouts, connection failures, 5xx) leave the remote outcome unknown;
// non-transient errors are definitive business rejections.
type DownstreamError struct {
	Peer      string
	Status    int
	Code      string
	Message   string
	Details   json.RawMessage
	Transient bool
	Timeout   bool
	Err       error
}

func (e *DownstreamError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Peer, e.Err)
	}
	return fmt.Sprintf("%s: status %d %s: %s", e.Peer, e.Status, e.Code, e.Message)
}

func (e *DownstreamError) Unwrap() error { return e.Err }

func asDownstream(err error) (*DownstreamError, bool) {
	var de *DownstreamError
	ok := errors.As(err, &de)
	return de, ok
}

// isRejection reports whether err is a definitive 4xx from a peer, optionally
// matching one of the given status codes.
func isRejection(err error, statuses ...int) bool {
	de, ok := asDownstream(err)
	if !ok || de.Transient {
		return false
	}
	if len(statuses) == 0 {
		return true
	}
	for _, s := range statuses {
		if de.Status == s {
			return true
		}
	}
	return false
}

func classify(peer string, resp *httpx.Response, err error) error {
	if err != nil {
		return &DownstreamError{Peer: peer, Transient: true, Timeout: httpx.IsTimeout(err), Err: err}
	}
	if resp.OK() {
		return nil
	}
	de := &DownstreamError{Peer: peer, Status: resp.Status, Transient: resp.Status >= 500 || resp.Status == http.StatusTooManyRequests}
	var env struct {
		Error struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(resp.Body, &env) == nil {
		de.Code, de.Message, de.Details = env.Error.Code, env.Error.Message, env.Error.Details
	}
	if de.Code == "" {
		de.Code = fmt.Sprintf("http_%d", resp.Status)
	}
	if de.Code == "operation_in_progress" {
		// An earlier attempt is still running remotely; its outcome is unknown.
		de.Transient = true
	}
	return de
}

type Clients struct {
	inventory   *httpx.Client
	payments    *httpx.Client
	fulfillment *httpx.Client
}

type ReservedItem struct {
	SKU            string `json:"sku"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int    `json:"unit_price_cents"`
}

type Reservation struct {
	ID         string         `json:"reservation_id"`
	Status     string         `json:"status"`
	Items      []ReservedItem `json:"items"`
	TotalCents int64          `json:"total_cents"`
}

func (c *Clients) Reserve(ctx context.Context, o *Order) (*Reservation, error) {
	items := make([]map[string]any, len(o.Items))
	for i, it := range o.Items {
		items[i] = map[string]any{"sku": it.SKU, "quantity": it.Quantity}
	}
	resp, err := c.inventory.Do(ctx, http.MethodPost, "/reservations",
		map[string]any{"order_id": o.ID, "items": items}, httpx.Idempotent())
	if err := classify(c.inventory.Peer(), resp, err); err != nil {
		return nil, err
	}
	var r Reservation
	if err := resp.Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *Clients) CommitReservation(ctx context.Context, orderID string) error {
	resp, err := c.inventory.Do(ctx, http.MethodPost, "/reservations/"+orderID+"/commit", nil, httpx.Idempotent())
	return classify(c.inventory.Peer(), resp, err)
}

func (c *Clients) ReleaseReservation(ctx context.Context, orderID, reason string) error {
	resp, err := c.inventory.Do(ctx, http.MethodPost, "/reservations/"+orderID+"/release",
		map[string]string{"reason": reason}, httpx.Idempotent())
	return classify(c.inventory.Peer(), resp, err)
}

type Payment struct {
	ID     string `json:"payment_id"`
	Status string `json:"status"`
}

func (c *Clients) AuthorizePayment(ctx context.Context, o *Order) (*Payment, error) {
	var amount int64
	if o.TotalCents != nil {
		amount = *o.TotalCents
	}
	resp, err := c.payments.Do(ctx, http.MethodPost, "/payments/authorize", map[string]any{
		"order_id":       o.ID,
		"customer_id":    o.CustomerID,
		"amount_cents":   amount,
		"currency":       o.Currency,
		"payment_method": o.PaymentMethod,
	}, httpx.Idempotent(), httpx.WithHeader("Idempotency-Key", "order-auth:"+o.ID))
	if err := classify(c.payments.Peer(), resp, err); err != nil {
		return nil, err
	}
	var p Payment
	if err := resp.Decode(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (c *Clients) VoidPayment(ctx context.Context, orderID string) error {
	resp, err := c.payments.Do(ctx, http.MethodPost, "/payments/"+orderID+"/void", nil, httpx.Idempotent())
	return classify(c.payments.Peer(), resp, err)
}

func (c *Clients) RequestShipment(ctx context.Context, o *Order) error {
	items := make([]map[string]any, len(o.Items))
	for i, it := range o.Items {
		items[i] = map[string]any{"sku": it.SKU, "quantity": it.Quantity}
	}
	resp, err := c.fulfillment.Do(ctx, http.MethodPost, "/shipments", map[string]any{
		"order_id":              o.ID,
		"customer_id":           o.CustomerID,
		"shipping_method":       o.ShippingMethod,
		"shipping_address":      o.ShippingAddress,
		"delivery_instructions": o.DeliveryInstructions,
		"items":                 items,
	}, httpx.Idempotent())
	return classify(c.fulfillment.Peer(), resp, err)
}

func (c *Clients) CancelShipment(ctx context.Context, orderID string) error {
	resp, err := c.fulfillment.Do(ctx, http.MethodPost, "/shipments/"+orderID+"/cancel", nil, httpx.Idempotent())
	return classify(c.fulfillment.Peer(), resp, err)
}
