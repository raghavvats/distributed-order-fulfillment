// Inventory owns the product catalog and stock levels. Stock is reserved
// per order in a single transaction and later committed (shipped) or
// released (order failed or cancelled). Unconfirmed reservations expire.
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
	a := app.New("inventory")
	pool := a.Database("inventory", app.Migrations(migrationsFS))

	store := &Store{pool: pool, log: a.Log}
	api := &API{
		store:      store,
		defaultTTL: config.Duration("RESERVATION_TTL", 10*time.Minute),
	}
	api.Routes(a.Router)

	a.Every("expire-reservations", config.Duration("RESERVATION_REAPER_INTERVAL", 15*time.Second), store.ExpireReservations)
	a.Every("replenish-stock", config.Duration("REPLENISH_INTERVAL", 30*time.Second), store.Replenish)
	a.Run()
}
