package db

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
	_ "modernc.org/sqlite"
)

var (
	Instance *sql.DB
	once     sync.Once
	// Postgres reports which SQL dialect the current connection speaks.
	Postgres bool
)

// Connect initializes the database connection.
func Connect() error {
	var err error
	once.Do(func() {
		err = connectInternal()
	})
	return err
}

func connectInternal() error {
	godotenv.Load() // Load .env file if it exists
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "file:./dev.db"
	}

	var driverName string
	// Basic heuristic: if it starts with postgres, use pgx
	if strings.HasPrefix(dbURL, "postgres://") || strings.HasPrefix(dbURL, "postgresql://") {
		driverName = "pgx"
	} else {
		driverName = "sqlite"
		sep := "?"
		if strings.Contains(dbURL, "?") {
			sep = "&"
		}
		dbURL += sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	}

	Postgres = driverName == "pgx"

	var err error
	Instance, err = sql.Open(driverName, dbURL)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}

	if errPing := Instance.Ping(); errPing != nil {
		return fmt.Errorf("failed to ping database: %w", errPing)
	}

	// Run auto migrations
	err = RunMigrations(Instance, driverName)
	return err
}

// Reconnect closes the current connection, reloads environment variables, and reconnects.
// This is useful during setup when the DATABASE_URL changes.
func Reconnect() error {
	if Instance != nil {
		Instance.Close()
	}
	// We don't use once.Do here because we explicitly want to reconnect
	return connectInternal()
}
