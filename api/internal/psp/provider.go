// Package psp defines the application boundary for hosted payment providers.
package psp

import (
	"context"
	"errors"

	"github.com/sojinkshibu/go-backend/payments/domain"
)

var (
	ErrInvalidRequest  = errors.New("invalid provider request")
	ErrNotFound        = errors.New("provider payment not found")
	ErrDeclined        = errors.New("payment declined")
	ErrConflict        = errors.New("provider payment state conflict")
	ErrUnauthorized    = errors.New("provider credentials rejected")
	ErrRateLimited     = errors.New("provider rate limit")
	ErrTimeout         = errors.New("provider call timed out")
	ErrUnavailable     = errors.New("payment provider unavailable")
	ErrInvalidResponse = errors.New("invalid provider response")
)

type Resource string

const (
	CheckoutSession Resource = "checkout"
	PaymentIntent   Resource = "payment"
	RefundRecord    Resource = "refund"
)

type Reference struct {
	Resource Resource
	ID       string
}

type CheckoutRequest struct {
	Key, PaymentID, Description string
	SuccessURL, CancelURL       string
	Money                       domain.Money
	ManualCapture               bool
}

type RefundRequest struct {
	Key, RefundID, PaymentID string
	Amount                   int64
}

type Checkout struct {
	ID, URL, PaymentID, Reference string
	Money                         domain.Money
	Complete, Paid, Expired       bool
}

type Payment struct {
	ID, Reference string
	Money         domain.Money
	State         PaymentState
}

type PaymentState string

const (
	AwaitingCustomer PaymentState = "awaiting_customer"
	Authorized       PaymentState = "authorized"
	Processing       PaymentState = "processing"
	Captured         PaymentState = "captured"
	Canceled         PaymentState = "canceled"
)

type Refund struct {
	ID, PaymentID, Reference string
	Money                    domain.Money
	Status                   string
}

type Result struct {
	Checkout Checkout
	Payment  Payment
	Refund   Refund
}

// Provider uses hosted Checkout for customer interaction. Authorize verifies
// the resulting authorization after the customer completes the hosted flow.
// Capture and Cancel operate on provider IDs resolved by trusted callers.
type Provider interface {
	CreateCheckout(context.Context, CheckoutRequest) (Checkout, error)
	Authorize(context.Context, string) (Payment, error)
	Capture(context.Context, string, string) (Payment, error)
	Cancel(context.Context, Reference, string) (Result, error)
	Refund(context.Context, RefundRequest) (Refund, error)
	GetPayment(context.Context, Reference) (Result, error)
}
