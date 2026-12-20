// Payments authorizes, captures and voids card payments through an external
// provider. Every operation is idempotent: it runs at most once per order
// and retries replay the stored outcome.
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
	a := app.New("payments")
	pool := a.Database("payments", app.Migrations(migrationsFS))

	provider := a.Client("payment-provider",
		config.String("PAYMENT_PROVIDER_URL", "http://payment-provider:8080"),
		config.Duration("PAYMENT_PROVIDER_TIMEOUT", 2*time.Second),
		config.Int("PAYMENT_PROVIDER_MAX_RETRIES", 1),
	)
	svc := &Service{
		pool:       pool,
		provider:   provider,
		log:        a.Log,
		staleAfter: config.Duration("OPERATION_STALE_AFTER", 30*time.Second),
	}
	(&API{svc: svc}).Routes(a.Router)
	a.Run()
}
