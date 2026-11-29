package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/usmanvirk/offline-basket/internal/basket"
	"github.com/usmanvirk/offline-basket/internal/httpapi"
	"github.com/usmanvirk/offline-basket/internal/store/postgres"
)

func benchStore(b *testing.B) *postgres.Store {
	b.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		b.Skip("DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		b.Fatal(err)
	}
	cfg.MaxConns = 32
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(p.Close)
	s := postgres.New(p)
	if err := s.Migrate(context.Background()); err != nil {
		b.Fatal(err)
	}
	if _, err := p.Exec(context.Background(), `TRUNCATE carts, cart_lines, applied_actions`); err != nil {
		b.Fatal(err)
	}
	return s
}

func batch(prefix string, n, skus int) []basket.Action {
	rng := rand.New(rand.NewSource(1))
	out := make([]basket.Action, n)
	for i := range out {
		out[i] = basket.Action{
			ID: fmt.Sprintf("%s-%05d", prefix, i), DeviceID: "phone", Seq: uint64(i + 1),
			Kind: basket.KindAdd, SKU: fmt.Sprintf("SKU-%03d", rng.Intn(skus)), Qty: 1,
		}
	}
	return out
}

// One tap on a cart that already holds 50 lines: the common case.
func BenchmarkSyncOneActionOn50Lines(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	basket.Sync(ctx, s, "u", batch("seed", 150, 50))
	var n atomic.Int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a := basket.Action{ID: fmt.Sprintf("n-%d", n.Add(1)), DeviceID: "d", Seq: uint64(1000 + i), Kind: basket.KindAdd, SKU: "SKU-001", Qty: 1}
		if _, err := basket.Sync(ctx, s, "u", []basket.Action{a}); err != nil {
			b.Fatal(err)
		}
	}
}

// A phone coming back with the largest allowed queue, onto an empty cart.
func BenchmarkSync200NewActions(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := basket.Sync(ctx, s, fmt.Sprintf("u%d", i), batch("a", 200, 50)); err != nil {
			b.Fatal(err)
		}
	}
}

// The same 200 again, which is what a retry after a lost response looks like.
func BenchmarkSync200Replay(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	as := batch("a", 200, 50)
	basket.Sync(ctx, s, "u", as)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := basket.Sync(ctx, s, "u", as); err != nil {
			b.Fatal(err)
		}
	}
}

// Different users in parallel: no shared row, so this is the throughput.
func BenchmarkSyncParallelDistinctUsers(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	var n atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		u := fmt.Sprintf("u%d", n.Add(1))
		i := 0
		for pb.Next() {
			i++
			a := basket.Action{ID: fmt.Sprintf("%s-%d", u, i), DeviceID: "d", Seq: uint64(i), Kind: basket.KindAdd, SKU: fmt.Sprintf("S%d", i%20), Qty: 1}
			if _, err := basket.Sync(ctx, s, u, []basket.Action{a}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// One user from many devices at once: every sync queues on one row lock.
func BenchmarkSyncParallelSameUser(b *testing.B) {
	s := benchStore(b)
	ctx := context.Background()
	var n atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		dev := fmt.Sprintf("dev%d", n.Add(1))
		i := 0
		for pb.Next() {
			i++
			a := basket.Action{ID: fmt.Sprintf("%s-%d", dev, i), DeviceID: dev, Seq: uint64(i), Kind: basket.KindAdd, SKU: fmt.Sprintf("S%d", i%20), Qty: 1}
			if _, err := basket.Sync(ctx, s, "shared", []basket.Action{a}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// The whole stack: HTTP, JSON in and out, Postgres.
func BenchmarkHTTPSyncOneAction(b *testing.B) {
	s := benchStore(b)
	h := httpapi.New(s, httpapi.HeaderAuth, slog.New(slog.NewTextHandler(io.Discard, nil))).Routes()
	var n atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		u := fmt.Sprintf("http-u%d", n.Add(1))
		i := 0
		for pb.Next() {
			i++
			body, _ := json.Marshal(map[string]any{"actions": []basket.Action{
				{ID: fmt.Sprintf("%s-%d", u, i), DeviceID: "d", Seq: uint64(i), Kind: basket.KindAdd, SKU: "S", Qty: 1}}})
			req := httptest.NewRequest("POST", "/v1/cart/sync", bytes.NewReader(body))
			req.Header.Set("X-User-Id", u)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Errorf("status %d: %s", rec.Code, rec.Body.String())
				return
			}
		}
	})
}
