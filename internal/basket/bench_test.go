package basket_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/usmanvirk/offline-basket/internal/basket"
	"github.com/usmanvirk/offline-basket/internal/store/memory"
)

func actions(n, skus int, rng *rand.Rand, prefix string) []basket.Action {
	out := make([]basket.Action, n)
	for i := range out {
		out[i] = basket.Action{
			ID: fmt.Sprintf("%s-%04d", prefix, i), DeviceID: fmt.Sprintf("dev%d", i%3),
			Seq: uint64(1 + rng.Intn(1000)), Kind: basket.KindAdd,
			SKU: fmt.Sprintf("SKU-%03d", rng.Intn(skus)), Qty: 1,
		}
	}
	return out
}

// 200 adds into a fresh cart over 50 SKUs, which is a full offline queue.
func BenchmarkApply200Adds(b *testing.B) {
	as := actions(200, 50, rand.New(rand.NewSource(1)), "a")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := basket.NewCart("u")
		for j := range as {
			c.Apply(as[j])
		}
	}
}

// The one line that is never pruned: adds with no absolute write behind them.
// A line is a set of deltas, and Qty sums the set, so the cost of each further
// add grows with how many there already are.
func BenchmarkApplyAddToALineWithNDeltas(b *testing.B) {
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("deltas=%d", n), func(b *testing.B) {
			c := basket.NewCart("u")
			for i := 0; i < n; i++ {
				c.Apply(basket.Action{ID: fmt.Sprintf("p%d", i), DeviceID: "d", Seq: uint64(i + 1), Kind: basket.KindAdd, SKU: "S", Qty: 1})
			}
			base := c.Clone()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cc := base.Clone()
				cc.Apply(basket.Action{ID: "new", DeviceID: "d", Seq: uint64(n + 5), Kind: basket.KindAdd, SKU: "S", Qty: 1})
			}
		})
	}
}

func BenchmarkSync200IntoEmptyMemory(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	as := actions(200, 50, rng, "a")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := memory.New()
		if _, err := basket.Sync(context.Background(), s, "u", as); err != nil {
			b.Fatal(err)
		}
	}
}

// A full replay of a batch that already landed: 200 duplicates.
func BenchmarkSync200ReplayMemory(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	as := actions(200, 50, rng, "a")
	s := memory.New()
	basket.Sync(context.Background(), s, "u", as)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		basket.Sync(context.Background(), s, "u", as)
	}
}

func BenchmarkView50Lines(b *testing.B) {
	c := basket.NewCart("u")
	for _, a := range actions(500, 50, rand.New(rand.NewSource(1)), "a") {
		c.Apply(a)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.View()
	}
}
