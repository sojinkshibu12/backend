// Package walletfunding exposes payment-side transactions to the wallet's Stripe adapter.
package walletfunding

import "github.com/sojinkshibu/go-backend/payments/internal/transactions"

type Store = transactions.WalletFunding
type Cursor = transactions.Cursor

var New = transactions.NewWalletFunding
var ParseCursor = transactions.ParseCursor
var ErrInsufficientFunds = transactions.ErrWalletFunds
var ErrRefundReview = transactions.ErrWalletRefundReview
var ErrCreditPending = transactions.ErrWalletCreditPending
var ErrNotFound = transactions.ErrNotFound
