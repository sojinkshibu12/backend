package main

import (
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/sojinkshibu/go-backend/account/logging"
	"github.com/sojinkshibu/go-backend/account/transaction"
)

var decimalRate = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,12})?$`)

type fxMarket struct {
	rates  map[string]string
	ledger *transaction.Service
	client *http.Client
}

func supportedCurrency(code string) bool {
	switch code {
	case "INR", "USD", "EUR", "GBP":
		return true
	}
	return false
}

func newFXMarket(raw string, ledger *transaction.Service) (fxMarket, error) {
	market := fxMarket{ledger: ledger, client: &http.Client{Timeout: 5 * time.Second}}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &market.rates); err != nil {
			return market, errors.New("WALLET_FX_RATES must be a JSON object of decimal strings")
		}
		for pair, rate := range market.rates {
			if len(pair) != 7 || pair[3] != '/' || !fxPair(pair[:3], pair[4:]) || parseRate(rate) == nil {
				return market, errors.New("WALLET_FX_RATES contains an invalid currency pair or rate")
			}
		}
	}
	return market, nil
}

func fxPair(base, quote string) bool {
	return base != quote && supportedCurrency(base) && supportedCurrency(quote)
}

func parseRate(value string) *big.Rat {
	if !decimalRate.MatchString(value) {
		return nil
	}
	rate, ok := new(big.Rat).SetString(value)
	if !ok || rate.Sign() <= 0 {
		return nil
	}
	return rate
}

func convertMinor(amount int64, raw string) (int64, bool) {
	rate := parseRate(raw)
	if amount <= 0 || rate == nil {
		return 0, false
	}
	total := rate.Mul(rate, new(big.Rat).SetInt64(amount))
	minor, remainder := new(big.Int), new(big.Int)
	minor.QuoRem(total.Num(), total.Denom(), remainder)
	if remainder.Lsh(remainder, 1).Cmp(total.Denom()) >= 0 {
		minor.Add(minor, big.NewInt(1))
	}
	return minor.Int64(), minor.IsInt64() && minor.Sign() > 0
}

func (f fxMarket) quote(w http.ResponseWriter, r *http.Request, _ uuid.UUID) {
	query := r.URL.Query()
	base, quote := query.Get("base"), query.Get("quote")
	amount, err := strconv.ParseInt(query.Get("amount_minor"), 10, 64)
	if err != nil || amount <= 0 || amount > 100_000_000 || !fxPair(base, quote) {
		paymentError(w, http.StatusBadRequest, "Enter a valid amount and two different supported currencies.")
		return
	}
	rate, executable := f.rates[base+"/"+quote]
	source, date := "Configured wallet rate", ""
	if !executable {
		source = "Frankfurter reference rate"
		values := url.Values{"base": {base}, "quotes": {quote}}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "https://api.frankfurter.dev/v2/rates?"+values.Encode(), nil)
		if err != nil {
			paymentError(w, http.StatusBadGateway, "Exchange rates are temporarily unavailable.")
			return
		}
		resp, err := f.client.Do(req)
		if err != nil {
			paymentError(w, http.StatusBadGateway, "Exchange rates are temporarily unavailable.")
			return
		}
		defer resp.Body.Close()
		var rates []struct {
			Base  string      `json:"base"`
			Quote string      `json:"quote"`
			Rate  json.Number `json:"rate"`
			Date  string      `json:"date"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&rates) != nil ||
			len(rates) != 1 || rates[0].Base != base || rates[0].Quote != quote {
			paymentError(w, http.StatusBadGateway, "Exchange rates are temporarily unavailable.")
			return
		}
		rate, date = rates[0].Rate.String(), rates[0].Date
	}
	result, ok := convertMinor(amount, rate)
	if !ok {
		paymentError(w, http.StatusUnprocessableEntity, "This amount cannot be represented in the target currency.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"base": base, "quote": quote, "rate": rate, "date": date, "source": source,
		"executable": executable, "amount_minor": amount, "converted_minor": result})
}

func (f fxMarket) convert(w http.ResponseWriter, r *http.Request, owner uuid.UUID) {
	var input struct {
		RequestID uuid.UUID `json:"request_id"`
		From      uuid.UUID `json:"from_account_id"`
		To        uuid.UUID `json:"to_account_id"`
		Base      string    `json:"base"`
		Quote     string    `json:"quote"`
		Amount    int64     `json:"amount_minor"`
		Proceeds  int64     `json:"converted_minor"`
	}
	if !walletJSON(w, r, &input) {
		return
	}
	rate, exists := f.rates[input.Base+"/"+input.Quote]
	if !exists {
		paymentError(w, http.StatusConflict, "This currency pair is available for estimates only.")
		return
	}
	proceeds, ok := convertMinor(input.Amount, rate)
	if !ok || input.Amount > 100_000_000 || proceeds != input.Proceeds {
		paymentError(w, http.StatusConflict, "Refresh the quote before converting.")
		return
	}
	result, err := f.ledger.Convert(r.Context(), transaction.Exchange{
		RequestID: input.RequestID, Owner: owner, From: input.From, To: input.To, Base: input.Base,
		Quote: input.Quote, Amount: input.Amount, Proceeds: proceeds,
	})
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, result)
	case errors.Is(err, transaction.ErrInsufficientFunds):
		paymentError(w, http.StatusUnprocessableEntity, "The source wallet has insufficient funds.")
	case errors.Is(err, transaction.ErrValidation), errors.Is(err, transaction.ErrCurrencyMismatch), errors.Is(err, transaction.ErrAccountNotActive):
		paymentError(w, http.StatusBadRequest, "Select two active wallets in the quoted currencies.")
	case errors.Is(err, transaction.ErrForbidden):
		paymentError(w, http.StatusForbidden, "Select wallets that belong to your account.")
	case errors.Is(err, transaction.ErrDuplicate):
		paymentError(w, http.StatusConflict, "This conversion request was already used.")
	default:
		logging.RequestLogger(r.Context()).Error("currency conversion failed", logging.DatabaseError(err))
		paymentError(w, http.StatusInternalServerError, "Currency conversion is temporarily unavailable.")
	}
}
