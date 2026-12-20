// Orders accepts customer orders and orchestrates the placement saga across
// inventory, payments and fulfillment.
package main

import (
	"embed"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/app"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func main() {
	a := app.New("orders")
	pool := a.Database("orders", app.Migrations(migrationsFS))
	cfg := loadConfig()

	store := &Store{pool: pool}
	clients := &Clients{
		inventory:   a.Client("inventory", cfg.InventoryURL, cfg.InventoryTimeout, cfg.MaxRetries),
		payments:    a.Client("payments", cfg.PaymentsURL, cfg.PaymentsTimeout, cfg.MaxRetries),
		fulfillment: a.Client("fulfillment", cfg.FulfillmentURL, cfg.FulfillmentTimeout, cfg.MaxRetries),
	}
	saga := &Saga{store: store, clients: clients, log: a.Log}
	(&API{store: store, saga: saga, log: a.Log}).Routes(a.Router)

	sweeper := &Sweeper{
		store:       store,
		saga:        saga,
		log:         a.Log,
		stuckAfter:  cfg.StuckAfter,
		retryLease:  15 * time.Second,
		finalizeAge: 10 * time.Second,
		batch:       25,
	}
	a.Every("order-recovery", cfg.SweepInterval, sweeper.Run)
	a.Run()
}
