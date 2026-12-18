//go:build postgres_test

package solitudes

import (
	"os"
	"strings"
	"testing"
)

// The site's connections run without JIT compilation unless the DSN asks
// for it.
func TestPostgresDatabaseConnectionsTurnJITOffUnlessConfigured(t *testing.T) {
	dsn := os.Getenv("SOLITUDES_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SOLITUDES_TEST_POSTGRES_DSN to a dedicated PostgreSQL test database")
	}
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	for configured, want := range map[string]string{dsn: "off", dsn + separator + "jit=on": "on"} {
		connections, err := openDatabaseConnections(configured)
		if err != nil {
			t.Fatal(err)
		}
		var jit string
		err = connections.QueryRow("SHOW jit").Scan(&jit)
		connections.Close()
		if err != nil || jit != want {
			t.Fatalf("jit is %q, want %q: %v", jit, want, err)
		}
	}
}
