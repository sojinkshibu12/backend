module github.com/sojinkshibu/go-backend/api

go 1.27.4

require (
	github.com/google/uuid v1.6.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/sojinkshibu/go-backend/account v0.0.0
	github.com/sojinkshibu/go-backend/payments v0.0.0-00010101000000-000000000000
	github.com/sojinkshibu/go-backend/users v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/klauspost/compress v1.15.9 // indirect
	github.com/pierrec/lz4/v4 v4.1.15 // indirect
	github.com/segmentio/kafka-go v0.4.51 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace github.com/sojinkshibu/go-backend/account => ../account

replace github.com/sojinkshibu/go-backend/payments => ../payments

replace github.com/sojinkshibu/go-backend/users => ../users
