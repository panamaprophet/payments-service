package integration

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func expect(t *testing.T, gotStatus int, got response, wantStatus int, wantError string) {
	t.Helper()

	if gotStatus != wantStatus || got.Error != wantError {
		t.Fatalf("got %d %q, want %d %q", gotStatus, got.Error, wantStatus, wantError)
	}
}

func expectBalances(t *testing.T, firms []firm, want ...int64) {
	t.Helper()

	for i, f := range firms {
		if got := balance(t, f); got != want[i] {
			t.Errorf("firm %d balance = %d, want %d", i, got, want[i])
		}
	}
}

func TestExampleRequest(t *testing.T) {
	firms := setup(t, 5_000_000, 50_000, 200_000)
	pinecrest, lopez, nair := firms[0], firms[1], firms[2]

	status, res := post(t, request(pinecrest.uuid,
		payment{"6250", nair.uuid, "Overflow returns, August 2026"},
		payment{"5800.5", nair.uuid, "Amended returns, August 2026"},
		payment{"1200.75", lopez.uuid, "Bookkeeping cleanup, 3 clients"},
	))

	expect(t, status, res, http.StatusCreated, "")

	if len(res.PaymentIDs) != 3 {
		t.Errorf("got %d payment ids, want 3", len(res.PaymentIDs))
	}

	expectBalances(t, firms, 3_674_875, 170_075, 1_405_050)
}

func TestFunds(t *testing.T) {
	t.Run("exact balance", func(t *testing.T) {
		firms := setup(t, 1000, 0)

		status, res := post(t, request(firms[0].uuid, payment{"10", firms[1].uuid, "fee"}))

		expect(t, status, res, http.StatusCreated, "")
		expectBalances(t, firms, 0, 1000)
	})

	t.Run("one cent short", func(t *testing.T) {
		firms := setup(t, 1000, 0)

		status, res := post(t, request(firms[0].uuid,
			payment{"5", firms[1].uuid, "fee"},
			payment{"5.01", firms[1].uuid, "fee"},
		))

		expect(t, status, res, http.StatusUnprocessableEntity, "insufficient_funds")
		expectBalances(t, firms, 1000, 0)

		if n := paymentCount(t); n != 0 {
			t.Errorf("got %d payments, want 0", n)
		}
	})
}

func TestUnknownFirms(t *testing.T) {
	t.Run("payer", func(t *testing.T) {
		firms := setup(t, 1000, 0)

		status, res := post(t, request("unknown", payment{"1", firms[1].uuid, "fee"}))

		expect(t, status, res, http.StatusNotFound, "payer_not_found")
	})

	t.Run("payee", func(t *testing.T) {
		firms := setup(t, 1000, 0)

		status, res := post(t, request(firms[0].uuid,
			payment{"1", firms[1].uuid, "fee"},
			payment{"1", "unknown", "fee"},
		))

		expect(t, status, res, http.StatusUnprocessableEntity, "payee_not_found")
		expectBalances(t, firms, 1000, 0)

		if n := paymentCount(t); n != 0 {
			t.Errorf("got %d payments, want 0", n)
		}
	})
}

func TestBalanceOverflowRollsBack(t *testing.T) {
	firms := setup(t, 1000, 0, 2_147_483_647-5)

	status, res := post(t, request(firms[0].uuid,
		payment{"1", firms[1].uuid, "fee"},
		payment{"0.06", firms[2].uuid, "fee"},
	))

	expect(t, status, res, http.StatusUnprocessableEntity, "balance_overflow")
	expectBalances(t, firms, 1000, 0, 2_147_483_647-5)

	if n := paymentCount(t); n != 0 {
		t.Errorf("got %d payments, want 0", n)
	}
}

func TestLimitBoundaries(t *testing.T) {
	t.Run("maximum amount", func(t *testing.T) {
		firms := setup(t, 100_000_000, 0)

		status, res := post(t, request(firms[0].uuid, payment{"1000000.00", firms[1].uuid, "fee"}))

		expect(t, status, res, http.StatusCreated, "")
		expectBalances(t, firms, 0, 100_000_000)
	})

	t.Run("maximum payments", func(t *testing.T) {
		firms := setup(t, 10_000, 0)
		ps := slices.Repeat([]payment{{"1", firms[1].uuid, "fee"}}, 100)

		status, res := post(t, request(firms[0].uuid, ps...))

		expect(t, status, res, http.StatusCreated, "")

		if len(res.PaymentIDs) != 100 {
			t.Errorf("got %d payment ids, want 100", len(res.PaymentIDs))
		}

		expectBalances(t, firms, 0, 10_000)
	})
}

func TestInvalidInput(t *testing.T) {
	firms := setup(t, 1000, 0)
	payer, payee := firms[0].uuid, firms[1].uuid

	tests := []struct {
		name string
		body []byte
		want string
	}{
		{"malformed json", []byte(`{"payer_firm_uuid":`), "invalid_json"},
		{"body too large", fmt.Appendf(nil, `{"payer_firm_uuid":%q,"payments":[{"description":"%s"}]}`, payer, strings.Repeat("a", 1<<20)), "body_too_large"},
		{"bad amount", request(payer, payment{"12.345", payee, "fee"}), "invalid_amount"},
		{"zero amount", request(payer, payment{"0.00", payee, "fee"}), "invalid_amount"},
		{"amount too large", request(payer, payment{"1000000.01", payee, "fee"}), "amount_too_large"},
		{"no payments", request(payer), "empty_payments"},
		{"too many payments", request(payer, slices.Repeat([]payment{{"1", payee, "fee"}}, 101)...), "too_many_payments"},
		{"same firm", request(payer, payment{"1", payer, "fee"}), "same_firm"},
		{"missing description", request(payer, payment{"1", payee, ""}), "missing_description"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, res := post(t, tt.body)
			expect(t, status, res, http.StatusBadRequest, tt.want)
		})
	}

	expectBalances(t, firms, 1000, 0)
}
