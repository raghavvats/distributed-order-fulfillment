// Gateway is the public entry point. It authenticates the caller (by
// X-User-ID in this system), assigns request ids and idempotency keys, and
// routes requests to the order and inventory services.
package main

import (
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/app"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpx"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/idem"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

var userPattern = regexp.MustCompile(`^u-\d{4}$`)

type Gateway struct {
	orders    *httpx.Client
	inventory *httpx.Client
}

func main() {
	a := app.New("gateway")
	g := &Gateway{
		// Order placement runs a multi-service saga, so it gets a long budget.
		orders: a.Client("orders",
			config.String("ORDERS_URL", "http://orders:8080"),
			config.Duration("ORDERS_TIMEOUT", 30*time.Second),
			config.Int("ORDERS_MAX_RETRIES", 1)),
		inventory: a.Client("inventory",
			config.String("INVENTORY_URL", "http://inventory:8080"),
			config.Duration("INVENTORY_TIMEOUT", 2*time.Second),
			config.Int("INVENTORY_MAX_RETRIES", 2)),
	}

	r := a.Router
	r.Handle("GET /api/v1/products", g.listProducts)
	r.Handle("GET /api/v1/products/{sku}", g.getProduct)
	r.Handle("POST /api/v1/orders", g.authenticated(g.createOrder))
	r.Handle("GET /api/v1/orders", g.authenticated(g.listOrders))
	r.Handle("GET /api/v1/orders/{id}", g.authenticated(g.getOrder))
	r.Handle("POST /api/v1/orders/{id}/cancel", g.authenticated(g.cancelOrder))
	a.Run()
}

func (g *Gateway) authenticated(next httpserver.HandlerFunc) httpserver.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !userPattern.MatchString(r.Header.Get(reqctx.HeaderUserID)) {
			return httpserver.NewError(http.StatusUnauthorized, "unauthenticated", "a valid X-User-ID header is required")
		}
		return next(w, r)
	}
}

// forward proxies a request to a downstream service and relays its
// response verbatim.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, c *httpx.Client, path string, opts ...httpx.Option) error {
	var body any
	if r.Method != http.MethodGet && r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return httpserver.BadRequest("invalid_body", "could not read request body")
		}
		if len(b) > 0 {
			body = b
		}
	}
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	resp, err := c.Do(r.Context(), r.Method, path, body, opts...)
	if err != nil {
		var he *httpx.Error
		if errors.As(err, &he) && he.Timeout {
			return httpserver.NewError(http.StatusGatewayTimeout, "upstream_timeout", c.Peer()+" did not respond in time")
		}
		return httpserver.NewError(http.StatusBadGateway, "upstream_unavailable", c.Peer()+" is unavailable")
	}
	for _, h := range []string{"Idempotent-Replayed", "Location"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	return httpserver.WriteRaw(w, resp.Status, resp.Body)
}

// catalogCacheControl lets browsers and CDNs reuse catalog responses briefly;
// stock levels shown on listings are advisory and re-checked at checkout.
const catalogCacheControl = "public, max-age=30, stale-while-revalidate=30"

func (g *Gateway) listProducts(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", catalogCacheControl)
	return g.forward(w, r, g.inventory, "/products")
}

func (g *Gateway) getProduct(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", catalogCacheControl)
	return g.forward(w, r, g.inventory, "/products/"+r.PathValue("sku"))
}

func (g *Gateway) createOrder(w http.ResponseWriter, r *http.Request) error {
	key := idem.KeyFrom(r)
	if key == "" {
		// Without a client key, the gateway can still safely retry its own hop.
		key = "gw-" + reqctx.From(r.Context()).RequestID
	} else if !idem.ValidKey(key) {
		return httpserver.BadRequest("invalid_idempotency_key", "Idempotency-Key must be 8-128 URL-safe characters")
	}
	return g.forward(w, r, g.orders, "/orders", httpx.Idempotent(), httpx.WithHeader(idem.Header, key))
}

func (g *Gateway) listOrders(w http.ResponseWriter, r *http.Request) error {
	return g.forward(w, r, g.orders, "/orders")
}

func (g *Gateway) getOrder(w http.ResponseWriter, r *http.Request) error {
	return g.forward(w, r, g.orders, "/orders/"+r.PathValue("id"))
}

func (g *Gateway) cancelOrder(w http.ResponseWriter, r *http.Request) error {
	return g.forward(w, r, g.orders, "/orders/"+r.PathValue("id")+"/cancel", httpx.Idempotent())
}
