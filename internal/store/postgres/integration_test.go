package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/usmanvirk/offline-basket/internal/basket"
	"github.com/usmanvirk/offline-basket/internal/httpapi"
	"github.com/usmanvirk/offline-basket/internal/store/memory"
	"github.com/usmanvirk/offline-basket/internal/store/postgres"
)

// Every replica runs Migrate on start, usually at the same moment. Plain
// CREATE TABLE IF NOT EXISTS is not safe against itself in Postgres: two
// sessions can both pass the existence check and one then fails on a catalog
// unique index. Run it from many connections against an empty database.
func TestConcurrentMigrateOnAnEmptyDatabase(t *testing.T) {
	admin := pool(t)
	ctx := context.Background()
	for round := 0; round < 5; round++ {
		name := fmt.Sprintf("migrate_race_%d_%d", os.Getpid(), round)
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })

		cfg := admin.Config().Copy()
		cfg.ConnConfig.Database = name
		cfg.MaxConns = 16
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		start := make(chan struct{})
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := postgres.New(p).Migrate(ctx); err != nil {
					errs <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		p.Close()
		for err := range errs {
			t.Fatalf("round %d: concurrent migrate failed: %v", round, err)
		}
	}
}

func act(id, dev string, seq uint64, kind basket.Kind, sku string, qty int) basket.Action {
	return basket.Action{ID: id, DeviceID: dev, Seq: seq, Kind: kind, SKU: sku, Qty: qty}
}

func randomActions(rng *rand.Rand, prefix string, n int) []basket.Action {
	devices := []string{"phone", "tablet", "laptop"}
	skus := []string{"A", "B", "C", "D"}
	kinds := []basket.Kind{basket.KindAdd, basket.KindAdd, basket.KindAdd, basket.KindSetQty, basket.KindRemove, basket.KindClear}
	out := make([]basket.Action, n)
	for i := range out {
		k := kinds[rng.Intn(len(kinds))]
		a := basket.Action{ID: fmt.Sprintf("%s-%03d", prefix, i), DeviceID: devices[rng.Intn(3)], Seq: uint64(1 + rng.Intn(20)), Kind: k}
		if k != basket.KindClear {
			a.SKU = skus[rng.Intn(len(skus))]
		}
		switch k {
		case basket.KindAdd:
			a.Qty = 1 + rng.Intn(3)
		case basket.KindSetQty:
			a.Qty = rng.Intn(6)
		}
		out[i] = a
	}
	return out
}

// The memory store is what the merge was developed against and Postgres is
// what runs. Feed both the same random batches in the same order and require
// the same carts, versions and per-action outcomes every time. This catches
// anything lost in the jsonb round trip that a hand written case would not.
func TestPostgresAgreesWithMemoryOnRandomBatches(t *testing.T) {
	pg := fresh(t)
	mem := memory.New()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(99))

	for b := 0; b < 150; b++ {
		user := fmt.Sprintf("u%d", b%5)
		batch := randomActions(rng, fmt.Sprintf("b%d", b), 1+rng.Intn(30))
		// Resend some of an earlier batch's ids to exercise the dedupe.
		if b%7 == 3 {
			batch = append(batch, randomActions(rand.New(rand.NewSource(int64(b-3))), fmt.Sprintf("b%d", b-3), 4)...)
		}
		want, err := basket.Sync(ctx, mem, user, batch)
		if err != nil {
			t.Fatal(err)
		}
		got, err := basket.Sync(ctx, pg, user, batch)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(want.Cart) != fmt.Sprint(got.Cart) || want.Version != got.Version {
			t.Fatalf("batch %d user %s: memory %v v%d, postgres %v v%d", b, user, want.Cart, want.Version, got.Cart, got.Version)
		}
		for i := range want.Results {
			if want.Results[i] != got.Results[i] {
				t.Fatalf("batch %d result %d: memory %v, postgres %v", b, i, want.Results[i], got.Results[i])
			}
		}
	}
}

// Twenty devices add to one SKU at the same moment, then all twenty replay
// everything at once. The quantity is the sum, and the replay changes nothing.
func TestConcurrentAddsSumAndReplaysChangeNothing(t *testing.T) {
	s := fresh(t)
	ctx := context.Background()
	const devices = 20

	run := func() {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for d := 0; d < devices; d++ {
			wg.Add(1)
			go func(d int) {
				defer wg.Done()
				<-start
				a := act(fmt.Sprintf("add-%02d", d), fmt.Sprintf("dev%02d", d), 1, basket.KindAdd, "SKU", 1)
				if _, err := basket.Sync(ctx, s, "shared-user", []basket.Action{a}); err != nil {
					t.Errorf("device %d: %v", d, err)
				}
			}(d)
		}
		close(start)
		wg.Wait()
	}
	run()
	res, err := basket.Sync(ctx, s, "shared-user", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Cart) != 1 || res.Cart[0].Qty != devices {
		t.Fatalf("cart %v, want %d of SKU", res.Cart, devices)
	}
	versionBefore := res.Version

	run() // every id is now a duplicate
	res, _ = basket.Sync(ctx, s, "shared-user", nil)
	if res.Cart[0].Qty != devices || res.Version != versionBefore {
		t.Fatalf("a full replay changed the cart: %v v%d (was v%d)", res.Cart, res.Version, versionBefore)
	}
}

// The same batch in a different order must land on the same cart in Postgres
// too, not only in the in process merge.
func TestBatchOrderDoesNotMatterInPostgres(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(5))
	for round := 0; round < 30; round++ {
		batch := randomActions(rng, fmt.Sprintf("r%d", round), 25)
		shuffled := append([]basket.Action(nil), batch...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

		a := fresh(t)
		want, err := basket.Sync(ctx, a, "u", batch)
		if err != nil {
			t.Fatal(err)
		}
		b := fresh(t)
		got, err := basket.Sync(ctx, b, "u", shuffled)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(want.Cart) != fmt.Sprint(got.Cart) {
			t.Fatalf("round %d: %v vs %v", round, want.Cart, got.Cart)
		}
	}
}

// Two users never block each other: while one user's cart row is locked by a
// slow transaction, another user's sync completes.
func TestOneUsersLockDoesNotBlockAnother(t *testing.T) {
	s := fresh(t)
	ctx := context.Background()
	hold := make(chan struct{})
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Tx(ctx, "slow", nil, func(c *basket.Cart, d basket.Dedupe) error {
			close(entered)
			<-hold
			return nil
		})
	}()
	<-entered
	finished := make(chan error, 1)
	go func() {
		_, err := basket.Sync(ctx, s, "other", []basket.Action{act("x", "d", 1, basket.KindAdd, "S", 1)})
		finished <- err
	}()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	close(hold)
	<-done
}

// The documented walk through, over HTTP against Postgres: two devices, a
// lost response and a retry, a removal and a stale add behind it.
func TestHTTPWalkthroughAgainstPostgres(t *testing.T) {
	s := fresh(t)
	h := httpapi.New(s, httpapi.HeaderAuth, slog.New(slog.NewTextHandler(io.Discard, nil))).Routes()
	call := func(as ...basket.Action) basket.SyncResult {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"actions": as})
		req := httptest.NewRequest("POST", "/v1/cart/sync", bytes.NewReader(body))
		req.Header.Set("X-User-Id", "demo")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		var out basket.SyncResult
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	qty := func(r basket.SyncResult, sku string) int {
		for _, it := range r.Cart {
			if it.SKU == sku {
				return it.Qty
			}
		}
		return 0
	}

	first := call(act("a1", "phone", 1, basket.KindAdd, "IPHONE", 1), act("a2", "phone", 2, basket.KindAdd, "PIXEL", 2))
	if qty(first, "IPHONE") != 1 || qty(first, "PIXEL") != 2 || first.Version != 2 {
		t.Fatalf("%+v", first)
	}
	retry := call(act("a1", "phone", 1, basket.KindAdd, "IPHONE", 1), act("a2", "phone", 2, basket.KindAdd, "PIXEL", 2))
	if retry.Counts()[basket.Duplicate] != 2 || retry.Version != 2 {
		t.Fatalf("retry: %+v", retry)
	}
	tablet := call(act("b1", "tablet", 2, basket.KindAdd, "IPHONE", 1))
	if qty(tablet, "IPHONE") != 2 {
		t.Fatalf("two devices adding the same item: %+v", tablet.Cart)
	}
	stale := call(act("c1", "phone", 9, basket.KindRemove, "PIXEL", 0), act("c2", "old", 1, basket.KindAdd, "PIXEL", 5))
	if stale.Results[0].Outcome != basket.Applied || stale.Results[1].Outcome != basket.Superseded || qty(stale, "PIXEL") != 0 {
		t.Fatalf("stale add behind a removal: %+v", stale)
	}
}
