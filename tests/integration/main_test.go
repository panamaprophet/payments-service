package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"bulkpayments/internal/server"
)

var (
	pool    *pgxpool.Pool
	baseURL string
)

func TestMain(m *testing.M) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		fmt.Println("TEST_DATABASE_URL is not set, skipping integration tests")
		return
	}

	migrationsURL, err := url.Parse(dsn)
	if err != nil {
		log.Fatal(err)
	}

	migrationsURL.Scheme = "pgx5"
	mg, err := migrate.New("file://../../migrations", migrationsURL.String())
	if err != nil {
		log.Fatal(err)
	}

	if err := mg.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		log.Fatal(err)
	}

	mg.Close()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		log.Fatal(err)
	}

	cfg.MaxConns = 32
	pool, err = pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		log.Fatal(err)
	}

	defer pool.Close()

	srv := httptest.NewServer(server.New(pool))

	defer srv.Close()

	baseURL = srv.URL

	m.Run()
}

type firm struct {
	id      int64
	uuid    string
	balance int64
}

func setup(t *testing.T, balances ...int64) []firm {
	t.Helper()

	ctx := context.Background()

	if _, err := pool.Exec(ctx, "TRUNCATE payments, firms RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}

	firms := make([]firm, 0, len(balances))

	for i, b := range balances {
		f := firm{balance: b}

		err := pool.QueryRow(ctx, `
			INSERT INTO firms (name, balance_cents, uuid)
			VALUES ($1, $2, gen_random_uuid()::text)
			RETURNING id, uuid`, fmt.Sprintf("firm %d", i), b).Scan(&f.id, &f.uuid)
		if err != nil {
			t.Fatal(err)
		}

		firms = append(firms, f)
	}

	t.Cleanup(func() { assertInvariants(t, firms) })

	return firms
}

func assertInvariants(t *testing.T, initial []firm) {
	t.Helper()

	ctx := context.Background()

	var orphans, nonPositive, selfPayments int

	err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE payer.id IS NULL OR payee.id IS NULL),
			count(*) FILTER (WHERE p.amount_cents IS NULL OR p.amount_cents <= 0),
			count(*) FILTER (WHERE p.payer_firm_id = p.payee_firm_id)
		FROM payments p
		LEFT JOIN firms payer ON payer.id = p.payer_firm_id
		LEFT JOIN firms payee ON payee.id = p.payee_firm_id`).Scan(&orphans, &nonPositive, &selfPayments)
	if err != nil {
		t.Fatal(err)
	}

	if orphans != 0 {
		t.Errorf("%d payments reference a missing firm", orphans)
	}

	if nonPositive != 0 {
		t.Errorf("%d payments have a non-positive amount", nonPositive)
	}

	if selfPayments != 0 {
		t.Errorf("%d payments have the payer as payee", selfPayments)
	}

	type firmFlow struct {
		ID      int64
		Balance int64
		NetFlow int64
	}

	rows, _ := pool.Query(ctx, `
		SELECT f.id, f.balance_cents,
			COALESCE((SELECT sum(amount_cents) FROM payments WHERE payee_firm_id = f.id), 0)
				- COALESCE((SELECT sum(amount_cents) FROM payments WHERE payer_firm_id = f.id), 0)
		FROM firms f`)
	flows, err := pgx.CollectRows(rows, pgx.RowToStructByPos[firmFlow])
	if err != nil {
		t.Fatal(err)
	}

	if len(flows) != len(initial) {
		t.Errorf("got %d firms, want %d", len(flows), len(initial))
	}

	var initialTotal, finalTotal int64
	initialByID := map[int64]int64{}

	for _, f := range initial {
		initialByID[f.id] = f.balance
		initialTotal += f.balance
	}

	for _, f := range flows {
		finalTotal += f.Balance

		start, ok := initialByID[f.ID]
		if !ok {
			t.Errorf("firm %d appeared during the test", f.ID)
			continue
		}

		if f.Balance < 0 {
			t.Errorf("firm %d has negative balance %d", f.ID, f.Balance)
		}

		if f.Balance-start != f.NetFlow {
			t.Errorf("firm %d balance changed by %d, payments net to %d", f.ID, f.Balance-start, f.NetFlow)
		}
	}

	if finalTotal != initialTotal {
		t.Errorf("total balance changed from %d to %d", initialTotal, finalTotal)
	}
}

type payment struct {
	Amount      string `json:"amount"`
	PayeeUUID   string `json:"payee_firm_uuid"`
	Description string `json:"description"`
}

func request(payerUUID string, payments ...payment) []byte {
	body, _ := json.Marshal(map[string]any{"payer_firm_uuid": payerUUID, "payments": payments})
	return body
}

type response struct {
	PaymentIDs []int64 `json:"payment_ids"`
	Error      string  `json:"error"`
}

func post(t *testing.T, body []byte) (int, response) {
	t.Helper()

	res, err := http.Post(baseURL+"/payments/bulk", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0, response{}
	}

	defer res.Body.Close()

	var r response

	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		t.Error(err)
	}

	return res.StatusCode, r
}

func balance(t *testing.T, f firm) int64 {
	t.Helper()

	var b int64

	if err := pool.QueryRow(context.Background(), "SELECT balance_cents FROM firms WHERE id = $1", f.id).Scan(&b); err != nil {
		t.Fatal(err)
	}

	return b
}

func paymentCount(t *testing.T) int {
	t.Helper()

	var n int

	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM payments").Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}
