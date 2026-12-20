package main

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
)

var skuPattern = regexp.MustCompile(`^[A-Z]{3}-\d{4}$`)

type API struct {
	store      *Store
	defaultTTL time.Duration
}

func (a *API) Routes(r *httpserver.Router) {
	r.Handle("GET /products", a.listProducts)
	r.Handle("GET /products/{sku}", a.getProduct)
	r.Handle("POST /reservations", a.reserve)
	r.Handle("GET /reservations/{order_id}", a.getReservation)
	r.Handle("POST /reservations/{order_id}/commit", a.commit)
	r.Handle("POST /reservations/{order_id}/release", a.release)
}

func queryInt(r *http.Request, key string, def, min, max int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func (a *API) listProducts(w http.ResponseWriter, r *http.Request) error {
	limit := queryInt(r, "limit", 24, 1, 100)
	offset := queryInt(r, "offset", 0, 0, 10000)
	products, err := a.store.ListProducts(r.Context(), r.URL.Query().Get("category"), limit, offset)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, map[string]any{"products": products, "limit": limit, "offset": offset})
}

func (a *API) getProduct(w http.ResponseWriter, r *http.Request) error {
	p, err := a.store.GetProduct(r.Context(), r.PathValue("sku"))
	if err != nil {
		return err
	}
	if p == nil {
		return httpserver.NotFound("product_not_found", "no product with that sku")
	}
	return httpserver.WriteJSON(w, http.StatusOK, p)
}

type reserveRequest struct {
	OrderID    string        `json:"order_id"`
	Items      []ItemRequest `json:"items"`
	TTLSeconds int           `json:"ttl_seconds,omitempty"`
}

func (a *API) reserve(w http.ResponseWriter, r *http.Request) error {
	var req reserveRequest
	if err := httpserver.DecodeJSON(r, &req); err != nil {
		return err
	}
	if req.OrderID == "" {
		return httpserver.BadRequest("invalid_request", "order_id is required")
	}
	if len(req.Items) == 0 || len(req.Items) > 50 {
		return httpserver.BadRequest("invalid_request", "between 1 and 50 items are required")
	}
	for _, it := range req.Items {
		if !skuPattern.MatchString(it.SKU) {
			return httpserver.BadRequest("invalid_sku", "malformed sku: "+it.SKU)
		}
		if it.Quantity <= 0 || it.Quantity > 100 {
			return httpserver.BadRequest("invalid_quantity", "quantity must be between 1 and 100")
		}
	}
	ttl := a.defaultTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}

	res, created, err := a.store.Reserve(r.Context(), req.OrderID, req.Items, ttl)
	var insufficient *InsufficientStockError
	var unknown *UnknownSKUError
	switch {
	case errors.As(err, &insufficient):
		return httpserver.Conflict("insufficient_inventory", insufficient.Error()).WithDetails(insufficient)
	case errors.As(err, &unknown):
		return httpserver.Unprocessable("unknown_sku", unknown.Error()).WithDetails(map[string]any{"skus": unknown.SKUs})
	case err != nil:
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return httpserver.WriteJSON(w, status, res)
}

func (a *API) getReservation(w http.ResponseWriter, r *http.Request) error {
	res, err := a.store.GetReservation(r.Context(), r.PathValue("order_id"))
	if errors.Is(err, ErrNotFound) {
		return httpserver.NotFound("reservation_not_found", "no reservation for that order")
	}
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, res)
}

func (a *API) commit(w http.ResponseWriter, r *http.Request) error {
	res, err := a.store.Commit(r.Context(), r.PathValue("order_id"))
	switch {
	case errors.Is(err, ErrNotFound):
		return httpserver.NotFound("reservation_not_found", "no reservation for that order")
	case errors.Is(err, ErrAlreadyClosed):
		return httpserver.Conflict("reservation_released", "reservation was already released or expired")
	case errors.Is(err, ErrNotCommittable):
		return httpserver.Conflict("invalid_state", "reservation cannot be committed")
	case err != nil:
		return err
	}
	a.store.log.InfoContext(r.Context(), "reservation committed",
		"order_id", r.PathValue("order_id"), "items", len(res.Items), "total_cents", res.TotalCents)
	return httpserver.WriteJSON(w, http.StatusOK, res)
}

type releaseRequest struct {
	Reason string `json:"reason"`
}

func (a *API) release(w http.ResponseWriter, r *http.Request) error {
	var req releaseRequest
	if r.ContentLength != 0 {
		if err := httpserver.DecodeJSON(r, &req); err != nil {
			return err
		}
	}
	res, err := a.store.Release(r.Context(), r.PathValue("order_id"), req.Reason)
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, res)
}
