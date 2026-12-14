//go:build integration_testdb

package mcpinteractions

import (
	"os"
	"testing"

	"personal-crm/backend/internal/testdb"
	"personal-crm/backend/tests/testsupport"
)

// TestMain clones a per-package template database (testdb.SetupPackage) and
// rewrites DATABASE_URL to the clone before running this package's tests. See
// backend/tests/testmain_integration_test.go for the full rationale.
func TestMain(m *testing.M) {
	os.Exit(testdb.SetupPackage(m, testdb.WithMigrationsPath(testsupport.GetMigrationsPath())))
}
