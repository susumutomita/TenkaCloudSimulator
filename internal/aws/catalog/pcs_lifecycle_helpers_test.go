package catalog

import (
	"context"
	"database/sql"
)

// pcsAcceptReferences stands in for the native EC2 and IAM stores in tests
// that do not exercise reference checks; those have their own tests in
// internal/aws.
func pcsAcceptReferences(context.Context, *sql.Tx, PCSReferences) error { return nil }
