// payment-provider is a stand-in for an external card processor. It is not
// part of the order fulfillment system; it exists so the payments service
// has a realistic remote dependency with latency, declines and test cards.
//
// Test payment methods:
//
//	tok_visa / anything else  approved
//	tok_decline               declined (card_declined)
//	tok_insufficient_funds    declined (insufficient_funds)
//	tok_error                 HTTP 500
//	tok_timeout               hangs for 30s
//
// Amounts above 1,000,000 cents are declined with amount_limit.
package main

import (
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/app"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
)

type authorization struct {
	ID          string `json:"id"`
	Reference   string `json:"reference"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	Status      string `json:"status"` // approved, declined, captured, voided
	DeclineCode string `json:"decline_code,omitempty"`
}

type provider struct {
	mu        sync.Mutex
	auths     map[string]*authorization
	byKey     map[string]*authorization
	baseDelay time.Duration
	jitter    time.Duration
}

func main() {
	a := app.New("payment-provider")
	p := &provider{
		auths:     map[string]*authorization{},
		byKey:     map[string]*authorization{},
		baseDelay: config.Duration("PROVIDER_BASE_LATENCY", 40*time.Millisecond),
		jitter:    config.Duration("PROVIDER_LATENCY_JITTER", 80*time.Millisecond),
	}
	a.Router.Handle("POST /v1/authorizations", p.authorize)
	a.Router.Handle("POST /v1/authorizations/{id}/capture", p.capture)
	a.Router.Handle("POST /v1/authorizations/{id}/void", p.void)
	a.Run()
}

func (p *provider) delay(r *http.Request) {
	d := p.baseDelay
	if p.jitter > 0 {
		d += time.Duration(rand.Int64N(int64(p.jitter)))
	}
	select {
	case <-time.After(d):
	case <-r.Context().Done():
	}
}

type authorizeRequest struct {
	Reference     string `json:"reference"`
	AmountCents   int64  `json:"amount_cents"`
	Currency      string `json:"currency"`
	PaymentMethod string `json:"payment_method"`
}

func (p *provider) authorize(w http.ResponseWriter, r *http.Request) error {
	var req authorizeRequest
	if err := httpserver.DecodeJSON(r, &req); err != nil {
		return err
	}
	p.delay(r)
	switch req.PaymentMethod {
	case "tok_error":
		return httpserver.NewError(http.StatusInternalServerError, "processor_error", "processor unavailable")
	case "tok_timeout":
		select {
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
			return nil
		}
	}

	key := r.Header.Get("Idempotency-Key")
	p.mu.Lock()
	defer p.mu.Unlock()
	if key != "" {
		if existing, ok := p.byKey[key]; ok {
			return httpserver.WriteJSON(w, http.StatusOK, existing)
		}
	}
	auth := &authorization{
		ID:          "auth_" + uuid.NewString()[:18],
		Reference:   req.Reference,
		AmountCents: req.AmountCents,
		Currency:    req.Currency,
		Status:      "approved",
	}
	switch {
	case req.PaymentMethod == "tok_decline":
		auth.Status, auth.DeclineCode = "declined", "card_declined"
	case req.PaymentMethod == "tok_insufficient_funds":
		auth.Status, auth.DeclineCode = "declined", "insufficient_funds"
	case req.AmountCents > 1_000_000:
		auth.Status, auth.DeclineCode = "declined", "amount_limit"
	}
	p.auths[auth.ID] = auth
	if key != "" {
		p.byKey[key] = auth
	}
	return httpserver.WriteJSON(w, http.StatusCreated, auth)
}

func (p *provider) transition(w http.ResponseWriter, r *http.Request, from, to string) error {
	p.delay(r)
	p.mu.Lock()
	defer p.mu.Unlock()
	auth, ok := p.auths[r.PathValue("id")]
	if !ok {
		return httpserver.NotFound("authorization_not_found", "unknown authorization")
	}
	switch auth.Status {
	case to:
		return httpserver.WriteJSON(w, http.StatusOK, auth)
	case from:
		auth.Status = to
		return httpserver.WriteJSON(w, http.StatusOK, auth)
	default:
		return httpserver.Conflict("invalid_state", "authorization is "+auth.Status)
	}
}

func (p *provider) capture(w http.ResponseWriter, r *http.Request) error {
	return p.transition(w, r, "approved", "captured")
}

func (p *provider) void(w http.ResponseWriter, r *http.Request) error {
	return p.transition(w, r, "approved", "voided")
}
