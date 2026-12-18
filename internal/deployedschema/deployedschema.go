// Package deployedschema creates, for tests, the tables of the version
// deployed before this one, so the migrations that upgrade it are tested
// on the tables they meet (see deployed_schema.sql).
package deployedschema

import (
	_ "embed"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

//go:embed deployed_schema.sql
var deployedSchema string

// statements are the statements of deployed_schema.sql, in order.
func statements() []string {
	var all []string
	var statement strings.Builder
	for _, line := range strings.Split(deployedSchema, "\n") {
		if strings.HasPrefix(line, "--") {
			continue
		}
		statement.WriteString(line)
		statement.WriteByte('\n')
		if strings.HasSuffix(strings.TrimSpace(line), ";") {
			all = append(all, strings.TrimSpace(statement.String()))
			statement.Reset()
		}
	}
	return all
}

// Create makes the deployed version's tables in the current schema of db,
// which must have none of them; uuid_generate_v4 must be there.
func Create(db *gorm.DB) error {
	for _, statement := range statements() {
		if err := db.Exec(statement).Error; err != nil {
			return fmt.Errorf("create the deployed tables: %w", err)
		}
	}
	return nil
}
