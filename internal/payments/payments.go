package payments

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	MaxPayments    = 100
	MaxAmountCents = 100_000_000
)

var (
	ErrEmptyPayments      = errors.New("empty payments")
	ErrTooManyPayments    = errors.New("too many payments")
	ErrInvalidAmount      = errors.New("amount must be positive")
	ErrAmountTooLarge     = errors.New("amount too large")
	ErrSameFirm           = errors.New("payee is the payer")
	ErrMissingDescription = errors.New("missing description")
	ErrPayerNotFound      = errors.New("payer not found")
	ErrPayeeNotFound      = errors.New("payee not found")
	ErrInsufficientFunds  = errors.New("insufficient funds")
	ErrBalanceOverflow    = errors.New("balance overflow")
	ErrBusy               = errors.New("firm is locked by another request")
)

type Payment struct {
	PayeeUUID   string
	AmountCents int64
	Description string
}

func CreateBulk(ctx context.Context, pool *pgxpool.Pool, payerUUID string, payments []Payment) ([]int64, error) {
	if len(payments) == 0 {
		return nil, ErrEmptyPayments
	}
	if len(payments) > MaxPayments {
		return nil, ErrTooManyPayments
	}
	uuids := []string{payerUUID}
	var total int64
	for _, p := range payments {
		switch {
		case p.AmountCents <= 0:
			return nil, ErrInvalidAmount
		case p.AmountCents > MaxAmountCents:
			return nil, ErrAmountTooLarge
		case p.PayeeUUID == payerUUID:
			return nil, ErrSameFirm
		case strings.TrimSpace(p.Description) == "":
			return nil, ErrMissingDescription
		}
		total += p.AmountCents
		uuids = append(uuids, p.PayeeUUID)
	}

	var created []int64
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
			return err
		}

		rows, _ := tx.Query(ctx, `
			SELECT id, uuid, balance_cents
			FROM firms
			WHERE uuid = ANY($1)
			ORDER BY id
			FOR UPDATE`, uuids)
		idByUUID := map[string]int64{}
		balances := map[int64]int64{}
		var id, balance int64
		var uuid string
		_, err := pgx.ForEachRow(rows, []any{&id, &uuid, &balance}, func() error {
			idByUUID[uuid] = id
			balances[id] = balance
			return nil
		})
		if err != nil {
			return err
		}

		payerID, ok := idByUUID[payerUUID]
		if !ok {
			return ErrPayerNotFound
		}
		deltas := map[int64]int64{payerID: -total}
		payerIDs := make([]int64, len(payments))
		payeeIDs := make([]int64, len(payments))
		amounts := make([]int64, len(payments))
		descriptions := make([]string, len(payments))
		for i, p := range payments {
			payeeID, ok := idByUUID[p.PayeeUUID]
			if !ok {
				return ErrPayeeNotFound
			}
			deltas[payeeID] += p.AmountCents
			payerIDs[i], payeeIDs[i], amounts[i], descriptions[i] = payerID, payeeID, p.AmountCents, p.Description
		}
		if balances[payerID] < total {
			return ErrInsufficientFunds
		}

		rows, _ = tx.Query(ctx, `
			INSERT INTO payments (payer_firm_id, payee_firm_id, amount_cents, description)
			SELECT * FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::text[])
			RETURNING id`, payerIDs, payeeIDs, amounts, descriptions)
		created, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}

		firmIDs := make([]int64, 0, len(deltas))
		firmDeltas := make([]int64, 0, len(deltas))
		for id, delta := range deltas {
			firmIDs = append(firmIDs, id)
			firmDeltas = append(firmDeltas, delta)
		}
		_, err = tx.Exec(ctx, `
			UPDATE firms
			SET balance_cents = firms.balance_cents + d.delta
			FROM unnest($1::bigint[], $2::bigint[]) AS d(id, delta)
			WHERE firms.id = d.id`, firmIDs, firmDeltas)
		return err
	})

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "55P03":
			return nil, ErrBusy
		case "22003":
			return nil, ErrBalanceOverflow
		}
	}
	if err != nil {
		return nil, err
	}
	return created, nil
}
