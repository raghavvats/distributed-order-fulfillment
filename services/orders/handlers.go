package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/idem"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
	"github.com/raghavvats/distributed-order-fulfillment/services/orders/internal/domain"
)

var (
	skuPattern           = regexp.MustCompile(`^[A-Z]{3}-\d{4}$`)
	paymentMethodPattern = regexp.MustCompile(`^tok_[a-z_]{2,32}$`)
	poBoxPattern         = regexp.MustCompile(`(?i)\bp\.?\s*o\.?\s*box\b`)
	shippingMethods      = map[string]bool{"standard": true, "express": true, "overnight": true}
	supportedCountries   = map[string]bool{"US": true, "CA": true, "GB": true, "DE": true, "FR": true, "NL": true, "AU": true}
)

const (
	maxLineItems   = 20
	maxQuantity    = 50
	sagaTimeout    = 45 * time.Second
	keyStaleWindow = 2 * time.Minute
)

type API struct {
	store *Store
	saga  *Saga
	log   *slog.Logger
}

func (a *API) Routes(r *httpserver.Router) {
	r.Handle("POST /orders", a.createOrder)
	r.Handle("GET /orders", a.listOrders)
	r.Handle("GET /orders/{id}", a.getOrder)
	r.Handle("POST /orders/{id}/cancel", a.cancelOrder)
	r.Handle("POST /orders/{id}/fulfilled", a.markFulfilled)
}

type CreateOrderRequest struct {
	Items                []Item  `json:"items"`
	Currency             string  `json:"currency,omitempty"`
	PaymentMethod        string  `json:"payment_method"`
	ShippingMethod       string  `json:"shipping_method"`
	ShippingAddress      Address `json:"shipping_address"`
	DeliveryInstructions *string `json:"delivery_instructions,omitempty"`
}

// normalize validates the request and merges duplicate SKUs.
func (req *CreateOrderRequest) normalize() error {
	if len(req.Items) == 0 || len(req.Items) > maxLineItems {
		return httpserver.BadRequest("invalid_items", "an order needs between 1 and 20 line items")
	}
	merged := map[string]int{}
	for _, it := range req.Items {
		if !skuPattern.MatchString(it.SKU) {
			return httpserver.BadRequest("invalid_sku", "malformed sku: "+it.SKU)
		}
		if it.Quantity < 1 || it.Quantity > maxQuantity {
			return httpserver.BadRequest("invalid_quantity", "quantity must be between 1 and 50")
		}
		merged[it.SKU] += it.Quantity
	}
	req.Items = req.Items[:0]
	for sku, q := range merged {
		if q > maxQuantity {
			return httpserver.BadRequest("invalid_quantity", "quantity must be between 1 and 50")
		}
		req.Items = append(req.Items, Item{SKU: sku, Quantity: q})
	}
	sort.Slice(req.Items, func(i, j int) bool { return req.Items[i].SKU < req.Items[j].SKU })

	if req.Currency == "" {
		req.Currency = "USD"
	}
	if req.Currency != "USD" {
		return httpserver.BadRequest("unsupported_currency", "only USD is supported")
	}
	if !paymentMethodPattern.MatchString(req.PaymentMethod) {
		return httpserver.BadRequest("invalid_payment_method", "payment_method must be a payment token")
	}
	if !shippingMethods[req.ShippingMethod] {
		return httpserver.BadRequest("invalid_shipping_method", "shipping_method must be standard, express or overnight")
	}
	addr := req.ShippingAddress
	if strings.TrimSpace(addr.Name) == "" || strings.TrimSpace(addr.Line1) == "" ||
		strings.TrimSpace(addr.City) == "" || strings.TrimSpace(addr.PostalCode) == "" {
		return httpserver.BadRequest("invalid_address", "shipping_address requires name, line1, city and postal_code")
	}
	if !supportedCountries[addr.Country] {
		return httpserver.Unprocessable("unsupported_destination", "we do not ship to "+addr.Country)
	}
	if req.ShippingMethod == "overnight" && poBoxPattern.MatchString(addr.Line1) {
		return httpserver.Unprocessable("unsupported_destination", "overnight delivery is not available to PO boxes")
	}
	if req.DeliveryInstructions != nil && len(*req.DeliveryInstructions) > 500 {
		return httpserver.BadRequest("invalid_delivery_instructions", "delivery_instructions is limited to 500 characters")
	}
	return nil
}

func customerFrom(r *http.Request) (string, error) {
	id := r.Header.Get(reqctx.HeaderUserID)
	if id == "" {
		return "", httpserver.NewError(http.StatusUnauthorized, "unauthenticated", "X-User-ID header is required")
	}
	return id, nil
}

func (a *API) createOrder(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	customerID, err := customerFrom(r)
	if err != nil {
		return err
	}
	key := idem.KeyFrom(r)
	if !idem.ValidKey(key) {
		return httpserver.BadRequest("idempotency_key_required", "a valid Idempotency-Key header is required")
	}
	var req CreateOrderRequest
	if err := httpserver.DecodeJSON(r, &req); err != nil {
		return err
	}
	if err := req.normalize(); err != nil {
		return err
	}

	claim, err := a.store.ClaimKey(ctx, key, customerID, idem.Hash(req), keyStaleWindow)
	if err != nil {
		return err
	}
	switch claim.State {
	case ClaimMismatch:
		return httpserver.Unprocessable("idempotency_key_reused", "idempotency key was already used with a different request")
	case ClaimCompleted:
		w.Header().Set("Idempotent-Replayed", "true")
		return httpserver.WriteRaw(w, claim.ResponseStatus, claim.ResponseBody)
	case ClaimInProgress:
		if claim.Stale && claim.OrderID != "" {
			// The original request died mid-saga; report the order as it is now.
			o, err := a.store.GetOrder(ctx, claim.OrderID)
			if err != nil {
				return err
			}
			out := orderOutcome(http.StatusOK, o)
			if o.Status.Terminal() {
				if err := a.store.CompleteKey(ctx, key, out.Status, out.Body); err != nil {
					return err
				}
			}
			w.Header().Set("Idempotent-Replayed", "true")
			return httpserver.WriteRaw(w, out.Status, out.Body)
		}
		return httpserver.Conflict("request_in_progress", "a request with this idempotency key is still being processed")
	}

	exists, err := a.store.CustomerExists(ctx, customerID)
	if err != nil {
		_ = a.store.ReleaseKey(ctx, key)
		return err
	}
	if !exists {
		e := httpserver.Unprocessable("unknown_customer", "customer does not exist")
		if err := a.store.CompleteKey(ctx, key, e.Status, httpserver.ErrorBody(e)); err != nil {
			return err
		}
		return e
	}

	o := &Order{
		ID:                   uuid.NewString(),
		CustomerID:           customerID,
		Currency:             req.Currency,
		Items:                req.Items,
		PaymentMethod:        req.PaymentMethod,
		ShippingMethod:       req.ShippingMethod,
		ShippingAddress:      req.ShippingAddress,
		DeliveryInstructions: req.DeliveryInstructions,
	}
	if err := a.store.CreateOrder(ctx, o, key); err != nil {
		_ = a.store.ReleaseKey(ctx, key)
		return err
	}
	a.log.InfoContext(ctx, "order submitted", "order_id", o.ID, "line_items", len(o.Items))

	// The saga must finish even if the client disconnects.
	sagaCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sagaTimeout)
	defer cancel()
	out, err := a.saga.Execute(sagaCtx, o)
	if err != nil {
		return err
	}
	if err := a.store.CompleteKey(sagaCtx, key, out.Status, out.Body); err != nil {
		return err
	}
	w.Header().Set("Location", "/orders/"+o.ID)
	return httpserver.WriteRaw(w, out.Status, out.Body)
}

func (a *API) loadOwnedOrder(r *http.Request) (*Order, error) {
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		return nil, httpserver.NotFound("order_not_found", "order not found")
	}
	o, err := a.store.GetOrder(r.Context(), id)
	if errors.Is(err, ErrOrderNotFound) {
		return nil, httpserver.NotFound("order_not_found", "order not found")
	}
	if err != nil {
		return nil, err
	}
	if user := r.Header.Get(reqctx.HeaderUserID); user != "" && user != o.CustomerID {
		return nil, httpserver.NotFound("order_not_found", "order not found")
	}
	return o, nil
}

func (a *API) getOrder(w http.ResponseWriter, r *http.Request) error {
	o, err := a.loadOwnedOrder(r)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, o)
}

func (a *API) listOrders(w http.ResponseWriter, r *http.Request) error {
	customerID, err := customerFrom(r)
	if err != nil {
		return err
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 || limit > 50 {
		limit = 20
	}
	orders, err := a.store.ListOrders(r.Context(), customerID, limit)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

func (a *API) cancelOrder(w http.ResponseWriter, r *http.Request) error {
	if _, err := customerFrom(r); err != nil {
		return err
	}
	o, err := a.loadOwnedOrder(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), sagaTimeout)
	defer cancel()
	updated, err := a.saga.Cancel(ctx, o)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, updated)
}

// markFulfilled is called by the fulfillment service once a shipment leaves
// the warehouse.
func (a *API) markFulfilled(w http.ResponseWriter, r *http.Request) error {
	o, err := a.loadOwnedOrder(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if o.Status == domain.Confirmed {
		if err := a.store.Transition(ctx, o.ID, domain.Confirmed, domain.FulfillmentRequested, TransitionOpts{}); err != nil && !errors.Is(err, ErrStaleTransition) {
			return err
		}
		o.Status = domain.FulfillmentRequested
	}
	switch o.Status {
	case domain.Fulfilled:
	case domain.FulfillmentRequested:
		if err := a.store.Transition(ctx, o.ID, domain.FulfillmentRequested, domain.Fulfilled, TransitionOpts{}); err != nil {
			if errors.Is(err, ErrStaleTransition) {
				return httpserver.Conflict("invalid_state", "order changed state concurrently")
			}
			return err
		}
	default:
		return httpserver.Conflict("invalid_state", "order is "+string(o.Status))
	}
	updated, err := a.store.GetOrder(ctx, o.ID)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, updated)
}
