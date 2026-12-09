package domain

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/currency"
)

type Currency string

func ParseCurrency(code string) (Currency, error) {
	if len(code) != 3 || code != strings.ToUpper(code) || code == "XXX" || code == "XTS" {
		return "", errors.New("currency must be an uppercase ISO 4217 code")
	}
	if _, err := currency.ParseISO(code); err != nil {
		return "", errors.New("currency must be an uppercase ISO 4217 code")
	}
	return Currency(code), nil
}

type Money struct {
	Minor    int64
	Currency Currency
}

func NewMoney(minor int64, code string) (Money, error) {
	if minor <= 0 {
		return Money{}, errors.New("amount_minor must be a positive integer")
	}
	unit, err := ParseCurrency(code)
	if err != nil {
		return Money{}, err
	}
	return Money{Minor: minor, Currency: unit}, nil
}

type PaymentStatus string

const (
	Pending    PaymentStatus = "pending"
	Authorized PaymentStatus = "authorized"
	Captured   PaymentStatus = "captured"
	Failed     PaymentStatus = "failed"
	Canceled   PaymentStatus = "canceled"
)

func (s PaymentStatus) IsEditable() bool { return s == Pending }

type Payment struct {
	ID          uuid.UUID
	Money       Money
	Status      PaymentStatus
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}
