package main

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
)

type API struct {
	store *Store
	log   *slog.Logger
}

func (a *API) Routes(r *httpserver.Router) {
	r.Handle("POST /shipments", a.create)
	r.Handle("GET /shipments/{order_id}", a.get)
	r.Handle("POST /shipments/{order_id}/cancel", a.cancel)
}

type createShipmentRequest struct {
	OrderID              string  `json:"order_id"`
	CustomerID           string  `json:"customer_id"`
	ShippingMethod       string  `json:"shipping_method"`
	ShippingAddress      Address `json:"shipping_address"`
	DeliveryInstructions *string `json:"delivery_instructions"`
	Items                []Item  `json:"items"`
}

func (a *API) create(w http.ResponseWriter, r *http.Request) error {
	var req createShipmentRequest
	if err := httpserver.DecodeJSON(r, &req); err != nil {
		return err
	}
	switch {
	case req.OrderID == "" || req.CustomerID == "":
		return httpserver.BadRequest("invalid_request", "order_id and customer_id are required")
	case len(req.Items) == 0:
		return httpserver.BadRequest("invalid_request", "a shipment needs at least one item")
	case req.ShippingAddress.Line1 == "" || req.ShippingAddress.Country == "":
		return httpserver.BadRequest("invalid_address", "shipping address is incomplete")
	}

	var instructions *string
	if req.DeliveryInstructions != nil {
		if trimmed := strings.TrimSpace(*req.DeliveryInstructions); trimmed != "" {
			instructions = &trimmed
		}
	}
	sh := &Shipment{
		OrderID:              req.OrderID,
		CustomerID:           req.CustomerID,
		ShippingMethod:       req.ShippingMethod,
		Address:              req.ShippingAddress,
		DeliveryInstructions: instructions,
		Items:                req.Items,
	}
	created, err := a.store.Create(r.Context(), sh)
	if err != nil {
		return err
	}
	stored, err := a.store.Get(r.Context(), req.OrderID)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		a.log.InfoContext(r.Context(), "shipment created", "order_id", req.OrderID, "items", len(req.Items))
	}
	return httpserver.WriteJSON(w, status, stored)
}

func (a *API) get(w http.ResponseWriter, r *http.Request) error {
	sh, err := a.store.Get(r.Context(), r.PathValue("order_id"))
	if errors.Is(err, ErrNotFound) {
		return httpserver.NotFound("shipment_not_found", "no shipment for that order")
	}
	if err != nil {
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, sh)
}

func (a *API) cancel(w http.ResponseWriter, r *http.Request) error {
	err := a.store.Cancel(r.Context(), r.PathValue("order_id"))
	switch {
	case errors.Is(err, ErrNotFound):
		return httpserver.NotFound("shipment_not_found", "no shipment for that order")
	case errors.Is(err, ErrNotCancelable):
		return httpserver.Conflict("shipment_in_progress", "shipment is already being processed")
	case err != nil:
		return err
	}
	return httpserver.WriteJSON(w, http.StatusOK, map[string]string{"order_id": r.PathValue("order_id"), "status": "CANCELLED"})
}
