package main

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sojinkshibu/go-backend/users/userdb"
)

func main() {
	ctx := context.Background()

	// Connect to PostgreSQL
	conn, err := pgxpool.New(
		ctx,
		"postgres://users_service:users_password@localhost:5433/users?sslmode=disable",
	)
	if err != nil {
		log.Fatal("Unable to connect to database:", err)
	}
	defer conn.Close()

	// Verify connection
	if err := conn.Ping(ctx); err != nil {
		log.Fatal("Database ping failed:", err)
	}

	fmt.Println("Database connected successfully!")

	// Initialize sqlc queries
	queries := userdb.New(conn)

	// Insert user
	user, err := queries.CreateUser(ctx, userdb.CreateUserParams{
		Email:        "test@example.com",
		PasswordHash: "hashed_password_here",
	})
	if err != nil {
		log.Fatal("Failed to create user:", err)
	}

	fmt.Println("User created successfully!")
	fmt.Println("ID:", user.ID)
	fmt.Println("Email:", user.Email)
}
