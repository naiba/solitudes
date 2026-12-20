// Package databaselog configures how GORM writes SQL to the application log.
package databaselog

import (
	"context"
	"io"
	"log"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const slowQueryThreshold = 200 * time.Millisecond

// New returns the GORM logger.
//
// GORM's default logger reported every "record not found" as an error, so
// scanners probing missing article slugs and the per-visitor feed lookups
// filled the container log with SQL, including visitor IPs as query values.
// Outside debug mode, missing records are therefore not logged and query values
// are withheld; real query errors and slow queries are still logged without
// colour codes. Debug mode keeps logging every query with its values.
func New(out io.Writer, debug bool) logger.Interface {
	level := logger.Warn
	if debug {
		level = logger.Info
	}
	return measuredLogger{logger.New(log.New(out, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             slowQueryThreshold,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: !debug,
		ParameterizedQueries:      !debug,
		Colorful:                  false,
	})}
}

// Trace receives unexpanded SQL. Never evaluate its callback just for metrics.
type measuredLogger struct{ logger.Interface }

var queries, slow, nanos atomic.Int64

type Stats struct{ Queries, Slow, MeanMS int64 }

func Snapshot() Stats {
	n := queries.Load()
	return Stats{n, slow.Load(), nanos.Load() / max(1, n) / int64(time.Millisecond)}
}
func (l measuredLogger) LogMode(level logger.LogLevel) logger.Interface {
	return measuredLogger{l.Interface.LogMode(level)}
}
func (l measuredLogger) ParamsFilter(ctx context.Context, sql string, args ...any) (string, []any) {
	return l.Interface.(gorm.ParamsFilter).ParamsFilter(ctx, sql, args...)
}
func (l measuredLogger) Trace(ctx context.Context, at time.Time, sql func() (string, int64), err error) {
	elapsed := time.Since(at)
	nanos.Add(elapsed.Nanoseconds())
	if elapsed > slowQueryThreshold {
		slow.Add(1)
	}
	queries.Add(1)
	l.Interface.Trace(ctx, at, sql, err)
}
