// Package domain defines the order lifecycle state machine.
//
//	PENDING -> INVENTORY_RESERVED -> PAYMENT_AUTHORIZED -> CONFIRMED -> FULFILLMENT_REQUESTED -> FULFILLED
//	   |              |                     |                  |                 |
//	   |              +---------------------+------------------+-----------------+--> COMPENSATING -> FAILED | CANCELLED
//	   +--> FAILED (rejected before anything was held)          (CONFIRMED / FULFILLMENT_REQUESTED only via cancellation
//	                                                              or a lost reservation)
package domain

import "fmt"

type Status string

const (
	Pending              Status = "PENDING"
	InventoryReserved    Status = "INVENTORY_RESERVED"
	PaymentAuthorized    Status = "PAYMENT_AUTHORIZED"
	Confirmed            Status = "CONFIRMED"
	FulfillmentRequested Status = "FULFILLMENT_REQUESTED"
	Fulfilled            Status = "FULFILLED"
	Compensating         Status = "COMPENSATING"
	Failed               Status = "FAILED"
	Cancelled            Status = "CANCELLED"
)

var transitions = map[Status][]Status{
	Pending:              {InventoryReserved, Compensating, Failed},
	InventoryReserved:    {PaymentAuthorized, Compensating},
	PaymentAuthorized:    {Confirmed, Compensating},
	Confirmed:            {FulfillmentRequested, Compensating},
	FulfillmentRequested: {Fulfilled, Compensating},
	Compensating:         {Failed, Cancelled},
}

// CanTransition reports whether from -> to is a legal lifecycle step.
func CanTransition(from, to Status) bool {
	for _, next := range transitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// Validate returns an error describing an illegal transition.
func Validate(from, to Status) error {
	if !CanTransition(from, to) {
		return fmt.Errorf("illegal order transition %s -> %s", from, to)
	}
	return nil
}

// Terminal states never change again.
func (s Status) Terminal() bool {
	return s == Fulfilled || s == Failed || s == Cancelled
}

// InFlight states are owned by a running saga step.
func (s Status) InFlight() bool {
	return s == Pending || s == InventoryReserved || s == PaymentAuthorized
}

// RequiresPayment lists states that are only reachable after a successful
// payment authorization.
func (s Status) RequiresPayment() bool {
	return s == Confirmed || s == FulfillmentRequested || s == Fulfilled
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case Pending, InventoryReserved, PaymentAuthorized, Confirmed, FulfillmentRequested,
		Fulfilled, Compensating, Failed, Cancelled:
		return true
	}
	return false
}
