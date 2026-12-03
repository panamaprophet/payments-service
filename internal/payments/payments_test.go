package payments

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestCreateBulkRules(t *testing.T) {
	valid := Payment{PayeeUUID: "payee", AmountCents: 100, Description: "fee"}

	with := func(change func(*Payment)) []Payment {
		p := valid
		change(&p)

		return []Payment{valid, p}
	}

	tests := []struct {
		name     string
		payments []Payment
		want     error
	}{
		{"empty", nil, ErrEmptyPayments},
		{"too many", slices.Repeat([]Payment{valid}, MaxPayments+1), ErrTooManyPayments},
		{"zero amount", with(func(p *Payment) { p.AmountCents = 0 }), ErrInvalidAmount},
		{"negative amount", with(func(p *Payment) { p.AmountCents = -1 }), ErrInvalidAmount},
		{"amount too large", with(func(p *Payment) { p.AmountCents = MaxAmountCents + 1 }), ErrAmountTooLarge},
		{"same firm", with(func(p *Payment) { p.PayeeUUID = "payer" }), ErrSameFirm},
		{"missing description", with(func(p *Payment) { p.Description = "" }), ErrMissingDescription},
		{"blank description", with(func(p *Payment) { p.Description = " \t" }), ErrMissingDescription},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := CreateBulk(context.Background(), nil, "payer", tt.payments); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}
