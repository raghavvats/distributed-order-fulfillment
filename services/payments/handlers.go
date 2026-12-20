package main

import (
	"net/http"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/idem"
)

var supportedCurrencies = map[string]bool{"USD": true, "CAD": true, "EUR": true, "GBP": true}

type API struct {
	svc *Service
}

func (a *API) Routes(r *httpserver.Router) {
	r.Handle("POST /payments/authorize", a.authorize)
	r.Handle("GET /payments/{order_id}", a.get)
	r.Handle("POST /payments/{order_id}/capture", a.capture)
	r.Handle("POST /payments/{order_id}/void", a.void)
}

func (a *API) authorize(w http.ResponseWriter, r *http.Request) error {
	key := idem.KeyFrom(r)
	if !idem.ValidKey(key) {
		return httpserver.BadRequest("idempotency_key_required", "a valid Idempotency-Key header is required")
	}
	var req AuthorizeRequest
	if err := httpserver.DecodeJSON(r, &req); err != nil {
		return err
	}
	switch {
	case req.OrderID == "":
		return httpserver.BadRequest("invalid_request", "order_id is required")
	case req.AmountCents <= 0:
		return httpserver.BadRequest("invalid_amount", "amount_cents must be positive")
	case !supportedCurrencies[req.Currency]:
		return httpserver.BadRequest("unsupported_currency", "currency is not supported")
	case req.PaymentMethod == "":
		return httpserver.BadRequest("invalid_request", "payment_method is required")
	}
	res, err := a.svc.Authorize(r.Context(), key, req, idem.Hash(req))
	if err != nil {
		return err
	}
	return writeResult(w, res)
}

func (a *API) get(w http.ResponseWriter, r *http.Request) error {
	p, err := a.svc.GetPayment(r.Context(), r.PathValue("order_id"))
	if err != nil {
		return err
	}
	if p == nil {
		return httpserver.NotFound("payment_not_found", "no payment for that order")
	}
	return httpserver.WriteJSON(w, http.StatusOK, p)
}

func operationKey(r *http.Request, op string) string {
	if k := idem.KeyFrom(r); k != "" {
		return k
	}
	return op + ":" + r.PathValue("order_id")
}

func (a *API) capture(w http.ResponseWriter, r *http.Request) error {
	res, err := a.svc.Capture(r.Context(), r.PathValue("order_id"), operationKey(r, "capture"))
	if err != nil {
		return err
	}
	return writeResult(w, res)
}

func (a *API) void(w http.ResponseWriter, r *http.Request) error {
	res, err := a.svc.Void(r.Context(), r.PathValue("order_id"), operationKey(r, "void"))
	if err != nil {
		return err
	}
	return writeResult(w, res)
}
