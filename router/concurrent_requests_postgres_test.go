//go:build postgres_test

package router

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// Each request gets an independent connection into this test's schema.
// A single connection would serialize the requests before they reach SQL.
func concurrentRequestDB(t *testing.T, fixture *gorm.DB) *gorm.DB {
	t.Helper()
	var schema string
	if err := fixture.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(os.Getenv("SOLITUDES_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema
	config.RuntimeParams["lock_timeout"] = "5s"
	pool := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetMaxOpenConns(2)
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	model.KeepTextValid(db)

	previous := solitudes.System.DB
	solitudes.System.DB = db
	t.Cleanup(func() { solitudes.System.DB = previous })
	return db
}
