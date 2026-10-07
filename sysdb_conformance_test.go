package turbine_test

import (
	"testing"

	"github.com/YakirOren/turbine"
	"github.com/YakirOren/turbine/sysdbtest"
	"github.com/pocketbase/pocketbase/tests"
)

// TestSQLiteConformance runs the SystemDatabase conformance suite against the
// built-in PocketBase/SQLite implementation.
func TestSQLiteConformance(t *testing.T) {
	sysdbtest.RunSuite(t, func(t *testing.T) turbine.SystemDatabase {
		app, err := tests.NewTestApp()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(app.Cleanup)
		if err := app.RunAppMigrations(); err != nil {
			t.Fatal(err)
		}
		return turbine.NewSQLiteSystemDatabase(app)
	})
}
