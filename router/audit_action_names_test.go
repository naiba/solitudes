package router

import (
	"slices"
	"testing"
)

// Every action a batch records is listed among the audit actions, which
// the audit page names and filters by, and which the translation check
// covers. "fediverse.post.release" was not: its records had no title and
// could not be filtered.
func TestEveryBatchAuditActionIsListed(t *testing.T) {
	for kind, operations := range batchOperations {
		for name, operation := range operations {
			if operation.audit != "" && !slices.Contains(auditActionNames, operation.audit) {
				t.Errorf("%s %s records %q, which auditActionNames does not list", kind, name, operation.audit)
			}
		}
	}
}
