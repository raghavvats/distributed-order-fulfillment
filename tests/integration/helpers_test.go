//go:build integration

// Package integration exercises the running stack (docker compose up) end to
// end through the API gateway, inspecting each service's schema directly to
// verify business invariants. Run with `make test-integration`.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	gatewayURL = envOr("GATEWAY_URL", "http://localhost:8080")
	adminDSN   = envOr("ADMIN_DATABASE_URL", "postgres://postgres:postgres@localhost:5433/dof?sslmode=disable")
	project    = envOr("COMPOSE_PROJECT", "dof")
	httpClient = &http.Client{Timeout: 90 * time.Second}
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func adminPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), adminDSN)
	if err != nil {
		t.Fatalf("connect admin db: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// createProduct inserts a dedicated product with no automatic reorder so a
// test fully controls its stock.
func createProduct(t *testing.T, pool *pgxpool.Pool, stock int) string {
	t.Helper()
	for i := 0; i < 50; i++ {
		sku := fmt.Sprintf("TST-%04d", rand.IntN(10000))
		tag, err := pool.Exec(context.Background(), `
			INSERT INTO inventory.products (sku, name, category, price_cents, available, reorder_point, reorder_quantity)
			VALUES ($1, 'Integration Test Item', 'test', 1500, $2, 0, 0)
			ON CONFLICT (sku) DO NOTHING`, sku, stock)
		if err != nil {
			t.Fatalf("insert product: %v", err)
		}
		if tag.RowsAffected() == 1 {
			return sku
		}
	}
	t.Fatal("could not allocate a test sku")
	return ""
}

func available(t *testing.T, pool *pgxpool.Pool, sku string) (int, int) {
	t.Helper()
	var avail, reserved int
	if err := pool.QueryRow(context.Background(),
		`SELECT available, reserved FROM inventory.products WHERE sku = $1`, sku).Scan(&avail, &reserved); err != nil {
		t.Fatalf("read stock: %v", err)
	}
	return avail, reserved
}

type orderReq struct {
	Items           []map[string]any  `json:"items"`
	PaymentMethod   string            `json:"payment_method"`
	ShippingMethod  string            `json:"shipping_method"`
	ShippingAddress map[string]string `json:"shipping_address"`
}

func newOrder(sku string, qty int, paymentMethod string) orderReq {
	return orderReq{
		Items:          []map[string]any{{"sku": sku, "quantity": qty}},
		PaymentMethod:  paymentMethod,
		ShippingMethod: "standard",
		ShippingAddress: map[string]string{
			"name": "Test Customer", "line1": "1 Test Way", "city": "Austin", "postal_code": "78701", "country": "US",
		},
	}
}

type apiResponse struct {
	Status   int
	Body     map[string]any
	Raw      []byte
	Replayed bool
}

// OrderID returns the order id from a success body or an error body.
func (r apiResponse) OrderID() string {
	if id, ok := r.Body["id"].(string); ok {
		return id
	}
	if e, ok := r.Body["error"].(map[string]any); ok {
		if d, ok := e["details"].(map[string]any); ok {
			if o, ok := d["order"].(map[string]any); ok {
				id, _ := o["id"].(string)
				return id
			}
		}
	}
	return ""
}

func (r apiResponse) ErrorCode() string {
	if e, ok := r.Body["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

func call(t *testing.T, method, path, user, key string, body any) apiResponse {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, gatewayURL+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", user)
	req.Header.Set("X-Request-ID", "it-"+uuid.NewString())
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := apiResponse{Status: resp.StatusCode, Raw: raw, Replayed: resp.Header.Get("Idempotent-Replayed") == "true"}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

func placeOrder(t *testing.T, user, key string, o orderReq) apiResponse {
	t.Helper()
	return call(t, http.MethodPost, "/api/v1/orders", user, key, o)
}

func orderStatus(t *testing.T, pool *pgxpool.Pool, id string) (string, string) {
	t.Helper()
	var status string
	var reason *string
	err := pool.QueryRow(context.Background(), `SELECT status, failure_reason FROM orders.orders WHERE id = $1`, id).Scan(&status, &reason)
	if err != nil {
		t.Fatalf("read order %s: %v", id, err)
	}
	if reason == nil {
		return status, ""
	}
	return status, *reason
}

func paymentStatus(t *testing.T, pool *pgxpool.Pool, orderID string) string {
	t.Helper()
	var status string
	err := pool.QueryRow(context.Background(), `SELECT status FROM payments.payments WHERE order_id = $1`, orderID).Scan(&status)
	if err == pgx.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatalf("read payment: %v", err)
	}
	return status
}

func reservationStatus(t *testing.T, pool *pgxpool.Pool, orderID string) string {
	t.Helper()
	var status string
	err := pool.QueryRow(context.Background(), `SELECT status FROM inventory.reservations WHERE order_id = $1`, orderID).Scan(&status)
	if err == pgx.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatalf("read reservation: %v", err)
	}
	return status
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

// pause freezes a service container for the duration of the test.
func pause(t *testing.T, service string) {
	t.Helper()
	name := fmt.Sprintf("%s-%s-1", project, service)
	if out, err := exec.Command("docker", "pause", name).CombinedOutput(); err != nil {
		t.Fatalf("docker pause %s: %v: %s", name, err, out)
	}
	unpaused := false
	unpause := func() {
		if unpaused {
			return
		}
		unpaused = true
		if out, err := exec.Command("docker", "unpause", name).CombinedOutput(); err != nil {
			t.Errorf("docker unpause %s: %v: %s", name, err, out)
		}
	}
	t.Cleanup(unpause)
	pausedServices[service] = unpause
}

var pausedServices = map[string]func(){}

func unpause(service string) {
	if fn, ok := pausedServices[service]; ok {
		fn()
		delete(pausedServices, service)
	}
}

// checkInvariants runs the queries from scripts/check_invariants.sql and
// fails the test on any violation.
func checkInvariants(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	sqlBytes, err := os.ReadFile("../../scripts/check_invariants.sql")
	if err != nil {
		t.Fatalf("read invariants: %v", err)
	}
	// Each invariant is an \echo line naming it, followed by one query.
	type check struct{ name, sql string }
	var checks []check
	for _, line := range strings.Split(string(sqlBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, `\echo`):
			name := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, `\echo`)), "'")
			checks = append(checks, check{name: name})
		case strings.HasPrefix(trimmed, "--"), trimmed == "", len(checks) == 0:
		default:
			checks[len(checks)-1].sql += strings.TrimSuffix(line, ";") + "\n"
		}
	}
	for _, c := range checks {
		name := c.name
		rows, err := pool.Query(context.Background(), c.sql)
		if err != nil {
			t.Fatalf("invariant %q: %v", name, err)
		}
		var violations []string
		for rows.Next() {
			vals, _ := rows.Values()
			violations = append(violations, fmt.Sprint(vals...))
		}
		rows.Close()
		if len(violations) > 0 {
			t.Errorf("invariant violated: %s: %v", name, violations)
		}
	}
}

func userFor(i int) string { return fmt.Sprintf("u-%04d", 1+i%50) }
