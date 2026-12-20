package main

import (
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
)

type Config struct {
	InventoryURL   string
	PaymentsURL    string
	FulfillmentURL string

	// Per-attempt timeouts for downstream calls. Payments includes a
	// round trip to the external provider, so it gets the most headroom.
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
		InventoryTimeout:   config.Duration("INVENTORY_TIMEOUT", 2*time.Second),
		PaymentsTimeout:    config.Duration("PAYMENTS_TIMEOUT", 3*time.Second),
		FulfillmentTimeout: config.Duration("FULFILLMENT_TIMEOUT", 2*time.Second),
		MaxRetries:         config.Int("DOWNSTREAM_MAX_RETRIES", 2),
		SweepInterval:      config.Duration("RECOVERY_SWEEP_INTERVAL", 5*time.Second),
		StuckAfter:         config.Duration("STUCK_ORDER_AFTER", 60*time.Second),
	}
}
