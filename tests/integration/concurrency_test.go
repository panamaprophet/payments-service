package integration

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func concurrently(n int, fn func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range n {
		wg.Go(func() {
			<-start
			fn(i)
		})
	}

	close(start)
	wg.Wait()
}

func TestDoubleSpend(t *testing.T) {
	firms := setup(t, 1000, 0)

	var mu sync.Mutex
	statuses := map[int]int{}

	concurrently(10, func(int) {
		status, _ := post(t, request(firms[0].uuid, payment{"3", firms[1].uuid, "fee"}))

		mu.Lock()
		statuses[status]++
		mu.Unlock()
	})

	if statuses[http.StatusCreated] != 3 || statuses[http.StatusUnprocessableEntity] != 7 {
		t.Errorf("got statuses %v, want 3 × 201 and 7 × 422", statuses)
	}

	expectBalances(t, firms, 100, 900)
}

func TestCrossPaymentsDoNotDeadlock(t *testing.T) {
	firms := setup(t, 100_000, 100_000)

	concurrently(100, func(i int) {
		from, to := firms[i%2], firms[1-i%2]

		status, res := post(t, request(from.uuid, payment{"1", to.uuid, "fee"}))
		if status != http.StatusCreated {
			t.Errorf("got %d %q, want 201", status, res.Error)
		}
	})

	expectBalances(t, firms, 100_000, 100_000)

	if n := paymentCount(t); n != 100 {
		t.Errorf("got %d payments, want 100", n)
	}
}

func TestLocksFirmsInIDOrder(t *testing.T) {
	firms := setup(t, 1000, 0)
	low, high := firms[0], firms[1]
	ctx := context.Background()

	if _, err := pool.Exec(ctx, "UPDATE firms SET name = name WHERE id = $1", low.id); err != nil {
		t.Fatal(err)
	}

	rows, _ := pool.Query(ctx, "SELECT id FROM firms")
	scanOrder, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(scanOrder, []int64{high.id, low.id}) {
		t.Fatalf("unordered scan returns %v, want the higher id first", scanOrder)
	}

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer holder.Rollback(ctx)

	if _, err := holder.Exec(ctx, "SELECT 1 FROM firms WHERE id = $1 FOR UPDATE", high.id); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 1)

	go func() {
		status, _ := post(t, request(low.uuid, payment{"1", high.uuid, "fee"}))
		done <- status
	}()

	waiting := false

	for started := time.Now(); !waiting && time.Since(started) < time.Second; time.Sleep(10 * time.Millisecond) {
		err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted)").Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
	}

	if !waiting {
		t.Fatal("request never waited for the held lock")
	}

	_, probeErr := pool.Exec(ctx, "SELECT 1 FROM firms WHERE id = $1 FOR UPDATE NOWAIT", low.id)
	if pgErr, ok := errors.AsType[*pgconn.PgError](probeErr); !ok || pgErr.Code != "55P03" {
		t.Errorf("firm %d was free while the request waited for firm %d, so firms are not locked in id order", low.id, high.id)
	}

	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if status := <-done; status != http.StatusCreated {
		t.Errorf("got %d, want 201", status)
	}

	expectBalances(t, firms, 900, 100)
}

func TestSharedPayeeWaitsForLocks(t *testing.T) {
	balances := append(slices.Repeat([]int64{1000}, 20), 0)
	firms := setup(t, balances...)
	payers, payee := firms[:20], firms[20]

	concurrently(len(payers), func(i int) {
		status, res := post(t, request(payers[i].uuid, payment{"5", payee.uuid, "fee"}))
		if status != http.StatusCreated {
			t.Errorf("got %d %q, want 201", status, res.Error)
		}
	})

	if got := balance(t, payee); got != 10_000 {
		t.Errorf("payee balance = %d, want 10000", got)
	}
}

func TestLockTimeout(t *testing.T) {
	firms := setup(t, 1000, 0)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SELECT 1 FROM firms WHERE id = $1 FOR UPDATE", firms[0].id); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	status, res := post(t, request(firms[0].uuid, payment{"1", firms[1].uuid, "fee"}))
	elapsed := time.Since(started)

	expect(t, status, res, http.StatusConflict, "busy")

	if elapsed < 2*time.Second {
		t.Errorf("request returned after %v, want at least the 2s lock timeout", elapsed)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	expectBalances(t, firms, 1000, 0)
}
