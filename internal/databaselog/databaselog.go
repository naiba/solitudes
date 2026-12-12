// Package databaselog configures how GORM writes SQL to the application log.
package databaselog

import (
	"io"
	"log"
	"time"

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
	return logger.New(log.New(out, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             slowQueryThreshold,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: !debug,
		ParameterizedQueries:      !debug,
		Colorful:                  false,
	})
}
