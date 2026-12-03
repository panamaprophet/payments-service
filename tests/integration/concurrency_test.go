package integration

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func concurrently(n int, fn func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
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
	a, b := firms[0], firms[1]

	concurrently(100, func(i int) {
		from, to := a, b
		if i%2 == 1 {
			from, to = b, a
		}
		if status, res := post(t, request(from.uuid, payment{"1", to.uuid, "fee"})); status != http.StatusCreated {
			t.Errorf("got %d %q, want 201", status, res.Error)
		}
	})

	expectBalances(t, firms, 100_000, 100_000)
	if n := paymentCount(t); n != 100 {
		t.Errorf("got %d payments, want 100", n)
	}
}

func TestSharedPayeeWaitsForLocks(t *testing.T) {
	balances := make([]int64, 21)
	for i := range 20 {
		balances[i] = 1000
	}
	firms := setup(t, balances...)
	payee := firms[20]

	concurrently(20, func(i int) {
		if status, res := post(t, request(firms[i].uuid, payment{"5", payee.uuid, "fee"})); status != http.StatusCreated {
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
