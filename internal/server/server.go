package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"bulkpayments/internal/money"
	"bulkpayments/internal/payments"
)

const maxBodyBytes = 1 << 20

type bulkRequest struct {
	PayerUUID string `json:"payer_firm_uuid"`
	Payments  []struct {
		Amount      string `json:"amount"`
		PayeeUUID   string `json:"payee_firm_uuid"`
		Description string `json:"description"`
	} `json:"payments"`
}

type errorResponse struct {
	status int
	code   string
}

var errorResponses = map[error]errorResponse{
	payments.ErrEmptyPayments:      {http.StatusBadRequest, "empty_payments"},
	payments.ErrTooManyPayments:    {http.StatusBadRequest, "too_many_payments"},
	payments.ErrInvalidAmount:      {http.StatusBadRequest, "invalid_amount"},
	payments.ErrAmountTooLarge:     {http.StatusBadRequest, "amount_too_large"},
	payments.ErrSameFirm:           {http.StatusBadRequest, "same_firm"},
	payments.ErrMissingDescription: {http.StatusBadRequest, "missing_description"},
	payments.ErrPayerNotFound:      {http.StatusNotFound, "payer_not_found"},
	payments.ErrBusy:               {http.StatusConflict, "busy"},
	payments.ErrPayeeNotFound:      {http.StatusUnprocessableEntity, "payee_not_found"},
	payments.ErrInsufficientFunds:  {http.StatusUnprocessableEntity, "insufficient_funds"},
	payments.ErrBalanceOverflow:    {http.StatusUnprocessableEntity, "balance_overflow"},
}

func New(pool *pgxpool.Pool) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /payments/bulk", func(w http.ResponseWriter, r *http.Request) {
		var req bulkRequest

		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req)
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			writeError(w, http.StatusBadRequest, "body_too_large")
			return
		}

		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json")
			return
		}

		ps := make([]payments.Payment, len(req.Payments))

		for i, p := range req.Payments {
			cents, err := money.ParseCents(p.Amount)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_amount")
				return
			}

			ps[i] = payments.Payment{PayeeUUID: p.PayeeUUID, AmountCents: cents, Description: p.Description}
		}

		ids, err := payments.CreateBulk(r.Context(), pool, req.PayerUUID, ps)
		if resp, known := errorResponses[err]; known {
			writeError(w, resp.status, resp.code)
			return
		}

		if err != nil {
			log.Printf("create bulk payments: %v", err)
			writeError(w, http.StatusInternalServerError, "internal")
			return
		}

		writeJSON(w, http.StatusCreated, map[string][]int64{"payment_ids": ids})
	})

	return mux
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
