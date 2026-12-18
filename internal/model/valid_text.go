package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
)

// KeepTextValid makes every text value db sends to PostgreSQL valid UTF-8
// without NUL characters, written or compared: PostgreSQL refuses both in
// text (SQLSTATE 22021). Text from other sites (Webmention sources,
// fediverse posts and accounts, feeds, discussions) can hold either, and
// each place that stored it had to remember to clean it; one that did not
// had its write refused at every try. A Webmention whose source held a
// byte 0xff stayed queued, fetched again at every pass and counted against
// the queue's quota for good. Invalid bytes become U+FFFD, NUL characters
// are dropped. Byte slices (bytea) are sent as they are.
//
// Call it once on a freshly opened db, before any session is made from it.
func KeepTextValid(db *gorm.DB) {
	pool := &validTextPool{ConnPool: db.ConnPool}
	db.ConnPool = pool
	db.Statement.ConnPool = pool
}

// ValidText is text as KeepTextValid stores it.
func ValidText(text string) string {
	if utf8.ValidString(text) && !strings.ContainsRune(text, 0) {
		return text
	}
	return strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "")
}

func validTextArgs(args []any) []any {
	var cleaned []any
	for i, arg := range args {
		// Compared by a flag: arguments can be slices (pq.StringArray),
		// which panic when compared as interfaces.
		value, changed := validTextArg(arg)
		if !changed {
			continue
		}
		if cleaned == nil {
			cleaned = append([]any(nil), args...)
		}
		cleaned[i] = value
	}
	if cleaned == nil {
		return args
	}
	return cleaned
}

func validTextArg(arg any) (any, bool) {
	switch value := arg.(type) {
	case string:
		if valid := ValidText(value); valid != value {
			return valid, true
		}
	case *string:
		if value != nil {
			if valid := ValidText(*value); valid != *value {
				return valid, true
			}
		}
	case driver.Valuer:
		// Arrays and other types sent as text (pq.StringArray).
		if sent, err := value.Value(); err == nil {
			if text, ok := sent.(string); ok {
				if valid := ValidText(text); valid != text {
					return valid, true
				}
			}
		}
	}
	return arg, false
}

type validTextPool struct{ gorm.ConnPool }

func (p *validTextPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return p.ConnPool.ExecContext(ctx, query, validTextArgs(args)...)
}

func (p *validTextPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return p.ConnPool.QueryContext(ctx, query, validTextArgs(args)...)
}

func (p *validTextPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return p.ConnPool.QueryRowContext(ctx, query, validTextArgs(args)...)
}

// BeginTx starts a transaction that keeps text valid too.
func (p *validTextPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	var tx gorm.ConnPool
	var err error
	switch beginner := p.ConnPool.(type) {
	case gorm.TxBeginner:
		tx, err = beginner.BeginTx(ctx, opts)
	case gorm.ConnPoolBeginner:
		tx, err = beginner.BeginTx(ctx, opts)
	default:
		return nil, gorm.ErrInvalidTransaction
	}
	if err != nil {
		return nil, err
	}
	return &validTextTx{validTextPool: validTextPool{ConnPool: tx}, db: p}, nil
}

// GetDBConn gives gorm's DB() the connections underneath.
func (p *validTextPool) GetDBConn() (*sql.DB, error) {
	if sqlDB, ok := p.ConnPool.(*sql.DB); ok {
		return sqlDB, nil
	}
	if connector, ok := p.ConnPool.(gorm.GetDBConnector); ok {
		return connector.GetDBConn()
	}
	return nil, gorm.ErrInvalidDB
}

// validTextTx is a transaction of a validTextPool. Only it commits: gorm
// takes a pool that commits for a transaction already open.
type validTextTx struct {
	validTextPool
	db *validTextPool
}

func (t *validTextTx) Commit() error {
	return t.ConnPool.(gorm.TxCommitter).Commit()
}

func (t *validTextTx) Rollback() error {
	return t.ConnPool.(gorm.TxCommitter).Rollback()
}

func (t *validTextTx) GetDBConn() (*sql.DB, error) { return t.db.GetDBConn() }
