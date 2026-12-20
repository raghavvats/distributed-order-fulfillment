package main

import (
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
)

type Config struct {
	InventoryURL   string
	PaymentsURL    string
	FulfillmentURL string

	// Timeouts for downstream calls, sized from current dashboard medians
	// with headroom. The gateway already retries order placement once with
	// the same idempotency key, so orders does not retry on its own; a slow
	// dependency should fail fast and let the saga compensate rather than
	// multiply load on it.
	InventoryTimeout   time.Duration
	PaymentsTimeout    time.Duration
	FulfillmentTimeout time.Duration
	MaxRetries         int

	SweepInterval time.Duration
	StuckAfter    time.Duration
}

func loadConfig() Config {
	return Config{
		InventoryURL:       config.String("INVENTORY_URL", "http://inventory:8080"),
		PaymentsURL:        config.String("PAYMENTS_URL", "http://payments:8080"),
		FulfillmentURL:     config.String("FULFILLMENT_URL", "http://fulfillment:8080"),
		InventoryTimeout:   config.Duration("INVENTORY_TIMEOUT", 250*time.Millisecond),
		PaymentsTimeout:    config.Duration("PAYMENTS_TIMEOUT", 100*time.Millisecond),
		FulfillmentTimeout: config.Duration("FULFILLMENT_TIMEOUT", 250*time.Millisecond),
		MaxRetries:         config.Int("DOWNSTREAM_MAX_RETRIES", 0),
		SweepInterval:      config.Duration("RECOVERY_SWEEP_INTERVAL", 5*time.Second),
		StuckAfter:         config.Duration("STUCK_ORDER_AFTER", 60*time.Second),
	}
}
