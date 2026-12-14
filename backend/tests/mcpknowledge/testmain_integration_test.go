//go:build integration_testdb

package mcpknowledge

import (
	"os"
	"testing"

	"personal-crm/backend/internal/testdb"
	"personal-crm/backend/tests/testsupport"
)

// databaseURL is DATABASE_URL as the test binary started with it, before
// SetupPackage rewrote it to the package's clone, so a child test process
// sets up a clone of its own from it.
var databaseURL = os.Getenv("DATABASE_URL")

// TestMain clones a per-package template database (testdb.SetupPackage) and
// rewrites DATABASE_URL to the clone before running this package's tests. See
// backend/tests/testmain_integration_test.go for the full rationale.
func TestMain(m *testing.M) {
	os.Exit(testdb.SetupPackage(m, testdb.WithMigrationsPath(testsupport.GetMigrationsPath())))
}
