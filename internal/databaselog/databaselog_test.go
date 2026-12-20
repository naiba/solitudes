package databaselog

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const visitorIP = "198.51.100.23"

// The PostgreSQL dialector explains "$n" placeholders with this pattern.
var postgresPlaceholder = regexp.MustCompile(`\$(\d+)\$?`)

func traceQuery(t *testing.T, databaseLogger logger.Interface, queryErr error) {
	t.Helper()
	filter, ok := databaseLogger.(gorm.ParamsFilter)
	if !ok {
		t.Fatal("database logger must implement gorm.ParamsFilter so query values can be withheld")
	}
	sql, vars := filter.ParamsFilter(context.Background(), `SELECT * FROM "feed_visits" WHERE ip = $1`, visitorIP)
	explained := logger.ExplainSQL(sql, postgresPlaceholder, `'`, vars...)
	databaseLogger.Trace(context.Background(), time.Now(), func() (string, int64) { return explained, 0 }, queryErr)
}

func TestProductionLoggerSkipsMissingRecords(t *testing.T) {
	var out bytes.Buffer
	traceQuery(t, New(&out, false), gorm.ErrRecordNotFound)
	if out.Len() != 0 {
		t.Fatalf("a missing record is a normal lookup result and must not be logged, got %q", out.String())
	}
}

func TestProductionLoggerReportsQueryErrorsWithoutValues(t *testing.T) {
	var out bytes.Buffer
	traceQuery(t, New(&out, false), errors.New("connection reset"))
	logged := out.String()
	if !strings.Contains(logged, "connection reset") || !strings.Contains(logged, `"feed_visits"`) {
		t.Fatalf("query errors must still be logged with the statement, got %q", logged)
	}
	if strings.Contains(logged, visitorIP) {
		t.Fatalf("production logs must not contain query values such as visitor IPs, got %q", logged)
	}
	if strings.Contains(logged, "\x1b[") {
		t.Fatalf("container logs must not contain terminal colour codes, got %q", logged)
	}
}

func TestDebugLoggerShowsEveryQueryWithValues(t *testing.T) {
	var out bytes.Buffer
	traceQuery(t, New(&out, true), nil)
	if !strings.Contains(out.String(), visitorIP) {
		t.Fatalf("debug mode must log every query with its values, got %q", out.String())
	}
}

func TestSlowQueryCountersPreserveFiltering(t *testing.T) {
	var out bytes.Buffer
	l := New(&out, false).LogMode(logger.Warn)
	before := Snapshot()
	traceQuery(t, l, nil)
	l.Trace(context.Background(), time.Now().Add(-slowQueryThreshold-time.Millisecond), func() (string, int64) { return "SELECT 1", 1 }, nil)
	got := Snapshot()
	if got.Queries != before.Queries+2 || got.Slow != before.Slow+1 || !strings.Contains(out.String(), "SELECT 1") || strings.Contains(out.String(), visitorIP) {
		t.Fatalf("before %+v after %+v log %q", before, got, out.String())
	}
}
