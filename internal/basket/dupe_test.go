package basket_test

import (
	"context"
	"testing"

	"github.com/usmanvirk/offline-basket/internal/basket"
	"github.com/usmanvirk/offline-basket/internal/store/memory"
)

// The same action id twice inside one batch: the second is a duplicate of the
// first, and the cart counts it once. A client that appends to its queue while
// a send is in flight can produce this.
func TestSameIDTwiceInOneBatchIsADuplicate(t *testing.T) {
	s := memory.New()
	a := basket.Action{ID: "x", DeviceID: "d", Seq: 1, Kind: basket.KindAdd, SKU: "S", Qty: 2}
	res, err := basket.Sync(context.Background(), s, "u", []basket.Action{a, a})
	if err != nil {
		t.Fatal(err)
	}
	if res.Results[0].Outcome != basket.Applied || res.Results[1].Outcome != basket.Duplicate {
		t.Fatalf("outcomes %v", res.Results)
	}
	if len(res.Cart) != 1 || res.Cart[0].Qty != 2 {
		t.Fatalf("cart %v, want 2 of S", res.Cart)
	}
	// And a later retry of the whole batch is all duplicates.
	res, _ = basket.Sync(context.Background(), s, "u", []basket.Action{a, a})
	if res.Counts()[basket.Duplicate] != 2 {
		t.Fatalf("retry outcomes %v", res.Results)
	}
}

// A rejected action does not use up its id: the client fixes and resends it.
func TestARejectedActionDoesNotBurnItsID(t *testing.T) {
	s := memory.New()
	bad := basket.Action{ID: "y", DeviceID: "d", Seq: 1, Kind: basket.KindAdd, SKU: "S", Qty: 0}
	good := basket.Action{ID: "y", DeviceID: "d", Seq: 1, Kind: basket.KindAdd, SKU: "S", Qty: 1}
	res, _ := basket.Sync(context.Background(), s, "u", []basket.Action{bad})
	if res.Results[0].Outcome != basket.Rejected {
		t.Fatalf("%v", res.Results)
	}
	res, _ = basket.Sync(context.Background(), s, "u", []basket.Action{good})
	if res.Results[0].Outcome != basket.Applied {
		t.Fatalf("a corrected resend was %v", res.Results[0].Outcome)
	}
}
