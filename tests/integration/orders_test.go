//go:build integration

package integration

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestConcurrentOrdersNeverOversell(t *testing.T) {
	pool := adminPool(t)
	const stock, buyers = 10, 40
	sku := createProduct(t, pool, stock)

	var wg sync.WaitGroup
	results := make([]apiResponse, buyers)
	for i := 0; i < buyers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = placeOrder(t, userFor(i), "it-"+uuid.NewString(), newOrder(sku, 1, "tok_visa"))
		}(i)
	}
	wg.Wait()

	created, rejected := 0, 0
	for _, r := range results {
		switch {
		case r.Status == http.StatusCreated:
			created++
		case r.Status == http.StatusConflict && r.ErrorCode() == "insufficient_inventory":
			rejected++
		default:
			t.Errorf("unexpected response %d: %s", r.Status, r.Raw)
		}
	}
	if created != stock || rejected != buyers-stock {
		t.Fatalf("created=%d rejected=%d, want %d and %d", created, rejected, stock, buyers-stock)
	}
	if avail, _ := available(t, pool, sku); avail != 0 {
		t.Fatalf("available = %d, want 0", avail)
	}
	var confirmed int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM orders.orders o JOIN orders.order_items i ON i.order_id = o.id
		WHERE i.sku = $1 AND o.payment_authorized_at IS NOT NULL`, sku).Scan(&confirmed); err != nil {
		t.Fatal(err)
	}
	if confirmed != stock {
		t.Fatalf("orders with authorized payment = %d, want %d", confirmed, stock)
	}
	checkInvariants(t, pool)
}

func TestDuplicateSubmissionsCreateOneOrder(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 50)
	key := "it-dup-" + uuid.NewString()
	body := newOrder(sku, 2, "tok_visa")

	var wg sync.WaitGroup
	results := make([]apiResponse, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = placeOrder(t, "u-0007", key, body)
		}(i)
	}
	wg.Wait()

	orderIDs := map[string]bool{}
	for _, r := range results {
		switch r.Status {
		case http.StatusCreated:
			orderIDs[r.OrderID()] = true
		case http.StatusConflict:
			if r.ErrorCode() != "request_in_progress" {
				t.Errorf("unexpected conflict: %s", r.Raw)
			}
		default:
			t.Errorf("unexpected response %d: %s", r.Status, r.Raw)
		}
	}
	if len(orderIDs) != 1 {
		t.Fatalf("expected exactly one order id across duplicates, got %v", orderIDs)
	}

	replay := placeOrder(t, "u-0007", key, body)
	if replay.Status != http.StatusCreated || !replay.Replayed {
		t.Fatalf("replay: status=%d replayed=%v body=%s", replay.Status, replay.Replayed, replay.Raw)
	}
	var orderID string
	for id := range orderIDs {
		orderID = id
	}
	if replay.OrderID() != orderID {
		t.Fatalf("replay returned order %s, want %s", replay.OrderID(), orderID)
	}

	var orders, auths int
	ctx := context.Background()
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM orders.idempotency_keys k JOIN orders.orders o ON o.id = k.order_id WHERE k.key = $1`, key).Scan(&orders)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM payments.payment_operations WHERE order_id = $1 AND operation = 'authorize'`, orderID).Scan(&auths)
	if orders != 1 || auths != 1 {
		t.Fatalf("orders=%d authorizations=%d, want 1 and 1", orders, auths)
	}
	if avail, _ := available(t, pool, sku); avail != 48 {
		t.Fatalf("available = %d, want 48 (stock taken once)", avail)
	}

	reused := placeOrder(t, "u-0007", key, newOrder(sku, 3, "tok_visa"))
	if reused.Status != http.StatusUnprocessableEntity || reused.ErrorCode() != "idempotency_key_reused" {
		t.Fatalf("reusing a key with a different body: %d %s", reused.Status, reused.Raw)
	}
	checkInvariants(t, pool)
}

func TestInsufficientInventoryFailsWithoutSideEffects(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 3)

	r := placeOrder(t, "u-0011", "it-"+uuid.NewString(), newOrder(sku, 5, "tok_visa"))
	if r.Status != http.StatusConflict || r.ErrorCode() != "insufficient_inventory" {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	if status, reason := orderStatus(t, pool, id); status != "FAILED" || reason != "insufficient_inventory" {
		t.Fatalf("order status = %s (%s)", status, reason)
	}
	if avail, reserved := available(t, pool, sku); avail != 3 || reserved != 0 {
		t.Fatalf("stock changed: available=%d reserved=%d", avail, reserved)
	}
	if ps := paymentStatus(t, pool, id); ps != "" {
		t.Fatalf("payment should not exist, got %s", ps)
	}
	checkInvariants(t, pool)
}

func TestPaymentDeclineReleasesInventory(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	r := placeOrder(t, "u-0012", "it-"+uuid.NewString(), newOrder(sku, 2, "tok_decline"))
	if r.Status != http.StatusPaymentRequired {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	if status, reason := orderStatus(t, pool, id); status != "FAILED" || reason != "payment_declined" {
		t.Fatalf("order status = %s (%s)", status, reason)
	}
	if avail, reserved := available(t, pool, sku); avail != 5 || reserved != 0 {
		t.Fatalf("stock not restored: available=%d reserved=%d", avail, reserved)
	}
	if rs := reservationStatus(t, pool, id); rs != "RELEASED" {
		t.Fatalf("reservation status = %s", rs)
	}
	if ps := paymentStatus(t, pool, id); ps != "DECLINED" {
		t.Fatalf("payment status = %s", ps)
	}
	checkInvariants(t, pool)
}

func TestProviderErrorCompensatesOrder(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	r := placeOrder(t, "u-0013", "it-"+uuid.NewString(), newOrder(sku, 1, "tok_error"))
	if r.Status != http.StatusServiceUnavailable || r.ErrorCode() != "payment_unavailable" {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	eventually(t, 45*time.Second, "order FAILED with stock released", func() bool {
		status, _ := orderStatus(t, pool, id)
		avail, _ := available(t, pool, sku)
		return status == "FAILED" && avail == 5
	})
	if ps := paymentStatus(t, pool, id); ps != "" && ps != "VOIDED" {
		t.Fatalf("payment status = %s, want none or VOIDED", ps)
	}
	checkInvariants(t, pool)
}

func TestPaymentsOutageIsCompensatedAfterRecovery(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	pause(t, "payments")
	r := placeOrder(t, "u-0014", "it-"+uuid.NewString(), newOrder(sku, 2, "tok_visa"))
	if r.Status != http.StatusServiceUnavailable {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	// Stock is released immediately even though the void cannot run yet.
	eventually(t, 10*time.Second, "stock released during outage", func() bool {
		avail, _ := available(t, pool, sku)
		return avail == 5
	})
	if status, _ := orderStatus(t, pool, id); status != "COMPENSATING" {
		t.Fatalf("order status during outage = %s, want COMPENSATING", status)
	}

	unpause("payments")
	eventually(t, 90*time.Second, "order FAILED after payments recovers", func() bool {
		status, _ := orderStatus(t, pool, id)
		return status == "FAILED"
	})
	if ps := paymentStatus(t, pool, id); ps != "" && ps != "VOIDED" {
		t.Fatalf("payment status = %s, want none or VOIDED", ps)
	}
	checkInvariants(t, pool)
}

func TestFulfillmentOutageDoesNotLoseConfirmedOrders(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	pause(t, "fulfillment")
	r := placeOrder(t, "u-0015", "it-"+uuid.NewString(), newOrder(sku, 1, "tok_visa"))
	if r.Status != http.StatusCreated {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	if status, _ := orderStatus(t, pool, id); status != "CONFIRMED" {
		t.Fatalf("order status during outage = %s, want CONFIRMED", status)
	}

	unpause("fulfillment")
	eventually(t, 90*time.Second, "order fulfilled and payment captured after recovery", func() bool {
		status, _ := orderStatus(t, pool, id)
		return status == "FULFILLED" && paymentStatus(t, pool, id) == "CAPTURED"
	})
	if rs := reservationStatus(t, pool, id); rs != "COMMITTED" {
		t.Fatalf("reservation status = %s, want COMMITTED", rs)
	}
	checkInvariants(t, pool)
}

func TestCancellationVoidsPaymentAndRestocks(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	r := placeOrder(t, "u-0016", "it-"+uuid.NewString(), newOrder(sku, 2, "tok_visa"))
	if r.Status != http.StatusCreated {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	c := call(t, http.MethodPost, "/api/v1/orders/"+id+"/cancel", "u-0016", "", nil)
	if c.Status != http.StatusOK {
		t.Fatalf("cancel: %d %s", c.Status, c.Raw)
	}
	eventually(t, 30*time.Second, "order CANCELLED", func() bool {
		status, _ := orderStatus(t, pool, id)
		return status == "CANCELLED"
	})
	if ps := paymentStatus(t, pool, id); ps != "VOIDED" {
		t.Fatalf("payment status = %s, want VOIDED", ps)
	}
	if avail, reserved := available(t, pool, sku); avail != 5 || reserved != 0 {
		t.Fatalf("stock not restored: available=%d reserved=%d", avail, reserved)
	}
	// Cancelling again is a no-op; the payment can no longer be captured.
	if again := call(t, http.MethodPost, "/api/v1/orders/"+id+"/cancel", "u-0016", "", nil); again.Status != http.StatusOK {
		t.Fatalf("second cancel: %d %s", again.Status, again.Raw)
	}
	checkInvariants(t, pool)
}

func TestCaptureIsIdempotent(t *testing.T) {
	pool := adminPool(t)
	sku := createProduct(t, pool, 5)

	r := placeOrder(t, "u-0017", "it-"+uuid.NewString(), newOrder(sku, 1, "tok_visa"))
	if r.Status != http.StatusCreated {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	id := r.OrderID()
	eventually(t, 60*time.Second, "payment captured by fulfillment", func() bool {
		return paymentStatus(t, pool, id) == "CAPTURED"
	})

	// Hammer the capture endpoint directly; it must never capture twice.
	paymentsURL := envOr("PAYMENTS_URL", "http://localhost:8083")
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, paymentsURL+"/payments/"+id+"/capture", nil)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("capture replay status %d", resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	var captures int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM payments.payment_operations WHERE order_id = $1 AND operation = 'capture'`, id).Scan(&captures)
	if captures != 1 {
		t.Fatalf("capture operations = %d, want 1", captures)
	}
	checkInvariants(t, pool)
}
