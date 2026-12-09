module github.com/sojinkshibu/go-backend/gateway

go 1.27.4

require (
	github.com/golang-jwt/jwt/v5 v5.3.1
	github.com/google/uuid v1.6.0
	github.com/rs/cors v1.11.1
	github.com/sojinkshibu/go-backend/payments v0.0.0
	golang.org/x/time v0.16.0
)

replace github.com/sojinkshibu/go-backend/payments => ../payments
