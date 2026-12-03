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

const (
	codeLockNotAvailable       = "55P03"
	codeNumericValueOutOfRange = "22003"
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

type lockedFirm struct {
	ID      int64
	UUID    string
	Balance int64
}

func CreateBulk(ctx context.Context, pool *pgxpool.Pool, payerUUID string, payments []Payment) ([]int64, error) {
	if len(payments) == 0 {
		return nil, ErrEmptyPayments
	}

	if len(payments) > MaxPayments {
		return nil, ErrTooManyPayments
	}

	var total int64
	uuids := []string{payerUUID}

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

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return nil, err
	}

	rows, _ := tx.Query(ctx, `
		SELECT id, uuid, balance_cents
		FROM firms
		WHERE uuid = ANY($1)
		ORDER BY id
		FOR UPDATE`, uuids)
	locked, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lockedFirm])
	if pgCode(err) == codeLockNotAvailable {
		return nil, ErrBusy
	}

	if err != nil {
		return nil, err
	}

	firms := make(map[string]lockedFirm, len(locked))

	for _, f := range locked {
		firms[f.UUID] = f
	}

	payer, ok := firms[payerUUID]
	if !ok {
		return nil, ErrPayerNotFound
	}

	deltas := map[int64]int64{payer.ID: -total}
	payerIDs := make([]int64, len(payments))
	payeeIDs := make([]int64, len(payments))
	amounts := make([]int64, len(payments))
	descriptions := make([]string, len(payments))

	for i, p := range payments {
		payee, ok := firms[p.PayeeUUID]
		if !ok {
			return nil, ErrPayeeNotFound
		}

		deltas[payee.ID] += p.AmountCents
		payerIDs[i], payeeIDs[i], amounts[i], descriptions[i] = payer.ID, payee.ID, p.AmountCents, p.Description
	}

	if payer.Balance < total {
		return nil, ErrInsufficientFunds
	}

	rows, _ = tx.Query(ctx, `
		INSERT INTO payments (payer_firm_id, payee_firm_id, amount_cents, description)
		SELECT * FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::text[])
		RETURNING id`, payerIDs, payeeIDs, amounts, descriptions)
	created, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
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
	if pgCode(err) == codeNumericValueOutOfRange {
		return nil, ErrBalanceOverflow
	}

	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return created, nil
}

func pgCode(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}

	return ""
}
