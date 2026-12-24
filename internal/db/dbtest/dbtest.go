// Package dbtest gives the integration tests of every package a real, empty
// PostgreSQL database. Only tests import it, so testcontainers never reaches
// the server binary.
package dbtest

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// postgresImage is the PostgreSQL the integration tests run against.
const postgresImage = "postgres:16-alpine"

// The tests of one package share one PostgreSQL container, started by the
// first test that needs it. Each test then works in its own database, so they
// can run in parallel without seeing each other. testcontainers removes the
// container when the test process exits.
var (
	containerOnce sync.Once
	containerURL  string
	errContainer  error
	databaseCount atomic.Int64
)

// NewDatabase returns the URL of a fresh, empty database. The test is skipped
// when Docker is not available; in CI that cannot hide a failure, because the
// coverage gate fails for a package whose integration tests did not run.
func NewDatabase(t *testing.T) string {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)

	containerOnce.Do(func() {
		// Not the test's context: the container outlives the first test.
		ctx := context.Background()
		container, err := postgres.Run(ctx, postgresImage,
			postgres.WithDatabase("postgres"),
			postgres.WithUsername("mailbox"),
			postgres.WithPassword("mailbox"),
			postgres.BasicWaitStrategies(),
		)
		if err != nil {
			errContainer = fmt.Errorf("start postgres: %w", err)
			return
		}
		containerURL, errContainer = container.ConnectionString(ctx, "sslmode=disable")
	})
	if errContainer != nil {
		t.Fatalf("postgres container: %v", errContainer)
	}

	admin, err := pgx.Connect(t.Context(), containerURL)
	if err != nil {
		t.Fatalf("connect as admin: %v", err)
	}
	defer func() {
		if err := admin.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("close admin connection: %v", err)
		}
	}()

	name := fmt.Sprintf("test_%d", databaseCount.Add(1))
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}

	parsed, err := url.Parse(containerURL)
	if err != nil {
		t.Fatalf("parse container url: %v", err)
	}
	parsed.Path = "/" + name
	return parsed.String()
}
