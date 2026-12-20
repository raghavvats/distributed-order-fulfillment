package domain

import "testing"

func TestHappyPathIsLegal(t *testing.T) {
	path := []Status{Pending, InventoryReserved, PaymentAuthorized, Confirmed, FulfillmentRequested, Fulfilled}
	for i := 0; i < len(path)-1; i++ {
		if err := Validate(path[i], path[i+1]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfirmationRequiresPaymentAuthorization(t *testing.T) {
	for _, from := range []Status{Pending, InventoryReserved, Compensating, Failed} {
		if CanTransition(from, Confirmed) {
			t.Fatalf("%s -> CONFIRMED must be illegal", from)
		}
	}
	if !CanTransition(PaymentAuthorized, Confirmed) {
		t.Fatal("PAYMENT_AUTHORIZED -> CONFIRMED must be legal")
	}
}

func TestTerminalStatesHaveNoExits(t *testing.T) {
	all := []Status{Pending, InventoryReserved, PaymentAuthorized, Confirmed, FulfillmentRequested,
		Fulfilled, Compensating, Failed, Cancelled}
	for _, from := range all {
		if !from.Terminal() {
			continue
		}
		for _, to := range all {
			if CanTransition(from, to) {
				t.Fatalf("terminal %s must not transition to %s", from, to)
			}
		}
	}
}

func TestEveryNonTerminalStateCanReachATerminalState(t *testing.T) {
	all := []Status{Pending, InventoryReserved, PaymentAuthorized, Confirmed, FulfillmentRequested, Compensating}
	for _, start := range all {
		seen := map[Status]bool{}
		queue := []Status{start}
		reached := false
		for len(queue) > 0 {
			s := queue[0]
			queue = queue[1:]
			if s.Terminal() {
				reached = true
				break
			}
			for _, next := range transitions[s] {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		if !reached {
			t.Fatalf("%s cannot reach a terminal state", start)
		}
	}
}

func TestFailedOnlyReachableWithoutHeldResourcesOrViaCompensation(t *testing.T) {
	for _, from := range []Status{InventoryReserved, PaymentAuthorized, Confirmed, FulfillmentRequested} {
		if CanTransition(from, Failed) {
			t.Fatalf("%s holds resources and must compensate before FAILED", from)
		}
	}
}
