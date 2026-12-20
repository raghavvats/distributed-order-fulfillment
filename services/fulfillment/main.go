// Fulfillment turns confirmed orders into shipments. A warehouse worker
// picks pending shipments, captures the payment, hands the parcel to a
// carrier and reports back to the order service.
package main

import (
	"embed"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/app"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func main() {
	a := app.New("fulfillment")
	pool := a.Database("fulfillment", app.Migrations(migrationsFS))

	store := &Store{pool: pool}
	worker := &Worker{
		store: store,
		payments: a.Client("payments",
			config.String("PAYMENTS_URL", "http://payments:8080"),
			config.Duration("PAYMENTS_TIMEOUT", 3*time.Second),
			config.Int("DOWNSTREAM_MAX_RETRIES", 2)),
		orders: a.Client("orders",
			config.String("ORDERS_URL", "http://orders:8080"),
			config.Duration("ORDERS_TIMEOUT", 2*time.Second),
			config.Int("DOWNSTREAM_MAX_RETRIES", 2)),
		log:         a.Log,
		pickDelay:   config.Duration("PICK_DELAY", 5*time.Second),
		maxAttempts: config.Int("SHIP_MAX_ATTEMPTS", 8),
	}
	(&API{store: store, log: a.Log}).Routes(a.Router)

	a.Every("ship-pending", config.Duration("WORKER_INTERVAL", 2*time.Second), worker.ShipPending)
	a.Every("notify-orders", config.Duration("NOTIFY_INTERVAL", 3*time.Second), worker.NotifyOrders)
	a.Run()
}
