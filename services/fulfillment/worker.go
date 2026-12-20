package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpx"
)

type Worker struct {
	store       *Store
	payments    *httpx.Client
	orders      *httpx.Client
	log         *slog.Logger
	pickDelay   time.Duration
	maxAttempts int
}

// ShipPending captures payment for picked shipments and hands them to a
// carrier. Payment is captured only when goods actually leave the warehouse.
func (w *Worker) ShipPending(ctx context.Context) error {
	batch, err := w.store.ClaimPending(ctx, w.pickDelay, 10)
	if err != nil {
		return err
	}
	for _, sh := range batch {
		w.ship(ctx, sh)
	}
	return nil
}

func (w *Worker) ship(ctx context.Context, sh claimedShipment) {
	resp, err := w.payments.Do(ctx, http.MethodPost, "/payments/"+sh.OrderID+"/capture", nil, httpx.Idempotent())
	switch {
	case err == nil && resp.OK():
		carrier := selectCarrier(sh.ShippingMethod, sh.Country)
		tracking := trackingNumber(carrier, sh.ID)
		if err := w.store.MarkShipped(ctx, sh.ID, carrier, tracking); err != nil {
			w.log.ErrorContext(ctx, "failed to record shipment", "order_id", sh.OrderID, "error", err.Error())
			return
		}
		w.log.InfoContext(ctx, "shipment dispatched", "order_id", sh.OrderID, "carrier", carrier, "tracking_number", tracking)
	case err == nil && resp.Status == http.StatusConflict:
		// The payment was voided or declined: the order was cancelled.
		reason := fmt.Sprintf("payment not capturable: %s", strings.TrimSpace(string(resp.Body)))
		if err := w.store.MarkCancelled(ctx, sh.ID, reason); err != nil {
			w.log.ErrorContext(ctx, "failed to cancel shipment", "order_id", sh.OrderID, "error", err.Error())
			return
		}
		w.log.WarnContext(ctx, "shipment cancelled, payment not capturable", "order_id", sh.OrderID)
	default:
		reason := "payment capture failed"
		if err != nil {
			reason = err.Error()
		} else {
			reason = fmt.Sprintf("payment capture returned %d", resp.Status)
		}
		held, rerr := w.store.Reschedule(ctx, sh.ID, sh.Attempts, w.maxAttempts, reason)
		if rerr != nil {
			w.log.ErrorContext(ctx, "failed to reschedule shipment", "order_id", sh.OrderID, "error", rerr.Error())
			return
		}
		if held {
			w.log.ErrorContext(ctx, "shipment placed on hold", "order_id", sh.OrderID, "attempts", sh.Attempts+1, "error", reason)
		} else {
			w.log.WarnContext(ctx, "shipment capture deferred", "order_id", sh.OrderID, "attempts", sh.Attempts+1, "error", reason)
		}
	}
}

// NotifyOrders tells the order service about dispatched shipments.
func (w *Worker) NotifyOrders(ctx context.Context) error {
	ids, err := w.store.Unnotified(ctx, 20)
	if err != nil {
		return err
	}
	for _, orderID := range ids {
		resp, err := w.orders.Do(ctx, http.MethodPost, "/orders/"+orderID+"/fulfilled", nil, httpx.Idempotent())
		if err != nil || resp.Status >= 500 {
			continue
		}
		if !resp.OK() {
			w.log.ErrorContext(ctx, "order service refused fulfillment update",
				"order_id", orderID, "response_status", resp.Status, "response", string(resp.Body))
		}
		if err := w.store.MarkNotified(ctx, orderID); err != nil {
			return err
		}
	}
	return nil
}

func selectCarrier(method, country string) string {
	switch {
	case country == "CA" && method == "standard":
		return "CanadaPost"
	case country != "US" && country != "CA":
		return "DHL"
	case method == "overnight":
		return "FedEx"
	case method == "express":
		return "UPS"
	default:
		return "USPS"
	}
}

func trackingNumber(carrier, shipmentID string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(shipmentID))
	return fmt.Sprintf("%s%016d", strings.ToUpper(carrier[:2]), h.Sum64()%1e16)
}
