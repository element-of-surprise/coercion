package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/gostdlib/db/safe"
	"github.com/gostdlib/db/sqlite"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

// plansBeforeRuntimeUpdate is the plans table as databases created before the runtime_update column have it.
const plansBeforeRuntimeUpdate = `
CREATE Table plans (
	id TEXT PRIMARY KEY,
	group_id TEXT NOT NULL,
	name TEXT NOT NULL,
	descr TEXT NOT NULL,
	meta BLOB,
	bypasschecks TEXT,
	prechecks TEXT,
	postchecks TEXT,
	contchecks TEXT,
	deferredchecks TEXT,
	deferredactions TEXT,
	blocks BLOB NOT NULL,
	state_status INTEGER NOT NULL,
	state_start INTEGER NOT NULL,
	state_end INTEGER NOT NULL,
	submit_time INTEGER NOT NULL,
	reason INTEGER
);`

// blocksBeforeBypassIfBypassed is the blocks table as databases created before the bypassifbypassed column have it.
const blocksBeforeBypassIfBypassed = `
CREATE Table blocks (
	id TEXT PRIMARY KEY,
	key TEXT,
	plan_id BLOB NOT NULL,
	name TEXT NOT NULL,
	descr TEXT NOT NULL,
	pos INTEGER NOT NULL,
	entrancedelay INTEGER NOT NULL,
	exitdelay INTEGER NOT NULL,
	bypasschecks TEXT,
	prechecks TEXT,
	postchecks TEXT,
	contchecks TEXT,
	deferredchecks TEXT,
	sequences BLOB NOT NULL,
	concurrency INTEGER NOT NULL,
	toleratedfailures INTEGER NOT NULL,
	state_status INTEGER NOT NULL,
	state_start INTEGER NOT NULL,
	state_end INTEGER NOT NULL
);`

// oldPlanID is the Plan row written into a database before it has the runtime_update column.
const oldPlanID = "0191d3a4-0000-7000-8000-000000000001"

func TestCreateTables(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// setup prepares the database before createTables runs on it. An error fails the row's setup.
		setup func(t *testing.T, conn *sqlite.Conn) error
		// wantOldRow is whether the Plan row setup wrote must still be there, with no runtime update.
		wantOldRow bool
	}{
		{
			name:  "Success: a new database gets the runtime_update column.",
			setup: func(t *testing.T, conn *sqlite.Conn) error { return nil },
		},
		{
			// Regression: CREATE TABLE IF NOT EXISTS left an existing plans table without runtime_update, so the
			// Plan heartbeat was never stored and startup recovery aged out Plans that were still running.
			name: "Success: a database created before runtime_update gets the column and keeps its Plans.",
			setup: func(t *testing.T, conn *sqlite.Conn) error {
				execSQL(t, conn, safe.NewSafe(plansBeforeRuntimeUpdate))
				execSQL(
					t,
					conn,
					safe.NewSafe(`INSERT INTO plans (id, group_id, name, descr, blocks, state_status, state_start, state_end, submit_time, reason)
					VALUES ('`+oldPlanID+`', '', 'old', 'old', '[]', 2, 1, 0, 1, 0);`),
				)
				return nil
			},
			wantOldRow: true,
		},
		{
			name: "Success: a database created before bypassifbypassed gets the column.",
			setup: func(t *testing.T, conn *sqlite.Conn) error {
				execSQL(t, conn, safe.NewSafe(blocksBeforeBypassIfBypassed))
				return nil
			},
		},
		{
			name: "Success: a database that already has the column is left as it is.",
			setup: func(t *testing.T, conn *sqlite.Conn) error {
				return createTables(t.Context(), conn)
			},
		},
	}

	for _, test := range tests {
		path := filepath.Join(t.TempDir(), uuid.New().String()+".db")
		conn, err := sqlite.OpenConn(path, sqlite.OpenReadWrite|sqlite.OpenCreate)
		if err != nil {
			t.Fatalf("TestCreateTables(%s): OpenConn: %s", test.name, err)
		}
		t.Cleanup(func() { conn.Close() })

		if err := test.setup(t, conn); err != nil {
			t.Fatalf("TestCreateTables(%s): setup: %s", test.name, err)
		}

		if err := createTables(t.Context(), conn); err != nil {
			t.Errorf("TestCreateTables(%s): got err == %s, want err == nil", test.name, err)
			continue
		}

		missing := false
		for _, c := range addedColumns {
			has, err := hasColumn(conn, c.table, c.name)
			if err != nil {
				t.Fatalf("TestCreateTables(%s): hasColumn: %s", test.name, err)
			}
			if !has {
				t.Errorf("TestCreateTables(%s): %s has no %s column, want it", test.name, c.table, c.name)
				missing = true
			}
		}
		if missing {
			continue
		}

		if !test.wantOldRow {
			continue
		}
		found := false
		var runtimeUpdate int64
		err = sqlitex.Execute(
			conn,
			safe.NewSafe(`SELECT runtime_update FROM plans WHERE id = $id;`),
			&sqlitex.ExecOptions{
				Named: map[string]any{"$id": oldPlanID},
				ResultFunc: func(stmt *sqlite.Stmt) error {
					found = true
					runtimeUpdate = stmt.GetInt64("runtime_update")
					return nil
				},
			},
		)
		if err != nil {
			t.Fatalf("TestCreateTables(%s): reading the old Plan row: %s", test.name, err)
		}
		if !found {
			t.Errorf("TestCreateTables(%s): the Plan row stored before the migration is gone", test.name)
			continue
		}
		if runtimeUpdate != 0 {
			t.Errorf("TestCreateTables(%s): got runtime_update %d on the old Plan row, want 0", test.name, runtimeUpdate)
		}
	}
}

// execSQL runs a statement that returns no rows.
func execSQL(t *testing.T, conn *sqlite.Conn, query safe.Query) {
	t.Helper()
	if err := sqlitex.ExecuteTransient(conn, query, nil); err != nil {
		t.Fatalf("execSQL(%s): %s", query, err)
	}
}
