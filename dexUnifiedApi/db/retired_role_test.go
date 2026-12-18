package dbutil_test

import (
	"testing"

	dbutil "dexunifiedapi/db"
	"dexunifiedapi/internal/testdb"
)

// TestEnsureAppRolesDropsRetiredMMControllerRole models prod after PR #112:
// dex_mm_controller still holds the app grants and default privileges but
// nothing connects with it any more. Reconciliation must drop it without
// deleting anything it happens to own.
func TestEnsureAppRolesDropsRetiredMMControllerRole(t *testing.T) {
	db := testdb.Open(t)
	cfg := publicRoleConfig(db, t, "")
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("bootstrap roles: %v", err)
	}

	setup := []string{
		`CREATE ROLE dex_mm_controller LOGIN PASSWORD 'old'`,
		`GRANT CONNECT ON DATABASE "` + cfg.DatabaseName + `" TO dex_mm_controller`,
		`GRANT USAGE ON SCHEMA public TO dex_mm_controller`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO dex_mm_controller`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO dex_mm_controller`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE dex_unified_api IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO dex_mm_controller`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE dex_unified_api IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO dex_mm_controller`,
		`CREATE TABLE retired_role_owned (id INT PRIMARY KEY)`,
		`INSERT INTO retired_role_owned VALUES (1)`,
		`ALTER TABLE retired_role_owned OWNER TO dex_mm_controller`,
	}
	for _, stmt := range setup {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("reconcile roles: %v", err)
	}

	var exists bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = 'dex_mm_controller')`).Scan(&exists); err != nil {
		t.Fatalf("check role: %v", err)
	}
	if exists {
		t.Fatal("dex_mm_controller still exists after reconciliation")
	}

	var owner string
	var rows int
	if err := db.QueryRow(`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'retired_role_owned'`).Scan(&owner); err != nil {
		t.Fatalf("owned table was dropped: %v", err)
	}
	if owner != "dex_unified_api" {
		t.Fatalf("owned table owner = %q, want dex_unified_api", owner)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM retired_role_owned`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("owned table rows = %d (err %v), want 1", rows, err)
	}

	// Repeated reconciliation is a no-op once the role is gone.
	if err := dbutil.EnsureAppRoles(db, cfg); err != nil {
		t.Fatalf("re-reconcile roles: %v", err)
	}
}
