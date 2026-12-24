// SPDX-License-Identifier: Apache-2.0

package roll_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xataio/pgroll/internal/testutils"
	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/roll"
)

// catalogState is databaseState plus everything pgroll's schema snapshot does
// not record, so a leftover trigger function or renamed table shows.
type catalogState struct {
	databaseState
	Objects []string
}

func readCatalogState(t *testing.T, mig *roll.Roll, db *sql.DB) catalogState {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
		SELECT o FROM (
			SELECT 'relation ' || c.relkind::text || ' ' || c.relname AS o
			FROM pg_class c WHERE c.relnamespace = $1::regnamespace
			UNION ALL
			SELECT 'column ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
				|| ' notnull=' || a.attnotnull
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
			WHERE c.relnamespace = $1::regnamespace AND a.attnum > 0 AND NOT a.attisdropped
			UNION ALL
			SELECT 'constraint ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid)
			FROM pg_constraint WHERE connamespace = $1::regnamespace AND contype <> 'n'
			UNION ALL
			SELECT 'index ' || pg_get_indexdef(indexrelid)
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relnamespace = $1::regnamespace
			UNION ALL
			SELECT 'function ' || proname FROM pg_proc WHERE pronamespace = $1::regnamespace
			UNION ALL
			SELECT 'trigger ' || tgname FROM pg_trigger tr JOIN pg_class c ON c.oid = tr.tgrelid
			WHERE c.relnamespace = $1::regnamespace AND NOT tr.tgisinternal
		) objects ORDER BY o`, cSchema)
	require.NoError(t, err)
	defer rows.Close()

	state := catalogState{databaseState: readDatabaseState(t, mig)}
	for rows.Next() {
		var object string
		require.NoError(t, rows.Scan(&object))
		state.Objects = append(state.Objects, object)
	}
	require.NoError(t, rows.Err())
	return state
}

func rawMigration(name, up, down string) *migrations.Migration {
	return &migrations.Migration{
		Name:       name,
		Operations: migrations.Operations{&migrations.OpRawSQL{Up: up, Down: down}},
	}
}

func createTableMigration(name string, tables ...string) *migrations.Migration {
	mig := &migrations.Migration{Name: name}
	for _, table := range tables {
		mig.Operations = append(mig.Operations, &migrations.OpCreateTable{
			Name: table,
			Columns: []migrations.Column{
				{Name: "id", Type: "integer", Pk: true},
				{Name: "status", Type: "text", Nullable: true},
			},
		})
	}
	return mig
}

func addColumnMigration(name, table, column string) *migrations.Migration {
	return &migrations.Migration{
		Name: name,
		Operations: migrations.Operations{&migrations.OpAddColumn{
			Table:  table,
			Column: migrations.Column{Name: column, Type: "text", Nullable: true},
		}},
	}
}

// createdTableTrain is the train of a deployment that made a table, grew it,
// and then changed a CHECK constraint on it with raw SQL.
func createdTableTrain() (first, second []*migrations.Migration) {
	swapCheck := func(check string) string {
		return `ALTER TABLE public.items DROP CONSTRAINT IF EXISTS items_check, ` +
			`ADD CONSTRAINT items_check CHECK (` + check + `)`
	}
	first = []*migrations.Migration{
		createTableMigration("01_create_items", "items", "item_batches"),
		rawMigration("02_check", swapCheck("status IS NOT NULL"),
			`ALTER TABLE public.items DROP CONSTRAINT items_check`),
		addColumnMigration("03_add_note", "items", "note"),
	}
	second = []*migrations.Migration{
		addColumnMigration("04_add_label", "items", "label"),
		addColumnMigration("05_searches_note", "searches", "note"),
		rawMigration("06_wider_check", swapCheck("status IS NOT NULL OR label IS NOT NULL"),
			swapCheck("status IS NOT NULL")),
		rawMigration("07_comment", `COMMENT ON TABLE public.items IS 'new'`, `COMMENT ON TABLE public.items IS NULL`),
	}
	return first, second
}

func execIn(t *testing.T, db *sql.DB, versionSchema, stmt string) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, fmt.Sprintf("SET search_path = %q", versionSchema))
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, stmt)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "RESET search_path")
	require.NoError(t, err)
}

// The inverse of the raw SQL runs at Complete, by when the inverse of the
// create_table has renamed the table away.
func TestSealedRevertRunsDeferredSQLOnATableItDrops(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
		ctx := context.Background()
		startLongNamesBoundary(t, mig)
		before := readCatalogState(t, mig, db)
		first, second := createdTableTrain()
		contractTrain(t, mig, first)
		contractTrain(t, mig, second)
		live := roll.VersionedSchemaName(cSchema, "07_comment")
		restored := roll.VersionedSchemaName(cSchema, longNamesBoundary)

		// Twice: re-running it undoes the inverses and applies them again.
		for range 2 {
			_, err := mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
			require.NoError(t, err)
		}

		// The fleet still on the reverted revision keeps its tables, columns
		// and CHECK; the restored one no longer sees them. The first row breaks
		// the CHECK the inverse of 06 would put back.
		execIn(t, db, live, `INSERT INTO items (id, label, note) VALUES (1, 'only the wider check allows this', 'n')`)
		execIn(t, db, live, `INSERT INTO item_batches (id) VALUES (1)`)
		execIn(t, db, live, `INSERT INTO searches (id, q, note) VALUES (1, 'q', 'n')`)
		execIn(t, db, live, `UPDATE items SET note = 'm' WHERE id = 1`)
		execIn(t, db, restored, `INSERT INTO searches (id, q) VALUES (2, 'q')`)
		execIn(t, db, restored, `UPDATE searches SET q = 'r' WHERE id = 1`)
		for versionSchema, want := range map[string][]string{
			live: {"item_batches", "items", "searches"}, restored: {"searches"},
		} {
			assert.Equal(t, want, viewsIn(t, db, versionSchema), versionSchema)
		}
		var n int
		require.NoError(t, db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %q.searches`, live)).Scan(&n))
		assert.Equal(t, 2, n)
		require.NoError(t, db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %q.items WHERE note = 'm'`, live)).Scan(&n))
		assert.Equal(t, 1, n)

		completeRevert(t, mig)
		assert.Equal(t, before, readCatalogState(t, mig, db))
	})
}

func viewsIn(t *testing.T, db *sql.DB, versionSchema string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT viewname FROM pg_views WHERE schemaname = $1 ORDER BY 1`, versionSchema)
	require.NoError(t, err)
	defer rows.Close()
	var views []string
	for rows.Next() {
		var view string
		require.NoError(t, rows.Scan(&view))
		views = append(views, view)
	}
	require.NoError(t, rows.Err())
	return views
}

// Each batch is applied and contracted on its own; the revert undoes them all.
func TestSealedRevertOfTablesTheTrainCreated(t *testing.T) {
	t.Parallel()

	const longTable = "a_table_whose_name_is_much_longer_than_forty_characters"
	notNull := false
	rename := func(name, from, to string) *migrations.Migration {
		return &migrations.Migration{Name: name, Operations: migrations.Operations{&migrations.OpRenameTable{From: from, To: to}}}
	}
	type batch = []*migrations.Migration

	for name, batches := range map[string][]batch{
		"typed column on it": {{
			createTableMigration("01_create", "items"), addColumnMigration("02_add", "items", "note"),
		}},
		"typed alter on it": {{
			createTableMigration("01_create", "items"),
			{Name: "02_alter", Operations: migrations.Operations{&migrations.OpAlterColumn{
				Table: "items", Column: "status", Nullable: &notNull, Up: "coalesce(status, '')", Down: "status",
			}}},
		}},
		"renamed, then changed by raw SQL": {
			{createTableMigration("01_create", "items")},
			{rename("02_rename", "items", "things")},
			{rawMigration("03_raw", `ALTER TABLE things ADD CONSTRAINT c CHECK (id > 0)`, `ALTER TABLE things DROP CONSTRAINT c`)},
		},
		"changed by raw SQL, then renamed": {{
			createTableMigration("01_create", "items"),
			rawMigration("02_raw", `ALTER TABLE items ADD CONSTRAINT c CHECK (id > 0)`, `ALTER TABLE items DROP CONSTRAINT c`),
			rename("03_rename", "items", "things"),
		}},
		"check that uses a function made by raw SQL": {{
			createTableMigration("01_create", "items"),
			rawMigration("02_function", `CREATE FUNCTION ok(integer) RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT $1 > 0'`,
				`DROP FUNCTION ok(integer)`),
			rawMigration("03_check", `ALTER TABLE items ADD CONSTRAINT c CHECK (ok(id))`, `ALTER TABLE items DROP CONSTRAINT c`),
		}},
		"trigger and function made by raw SQL": {{
			createTableMigration("01_create", "items"),
			rawMigration("02_trigger",
				`CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
				 CREATE TRIGGER touch BEFORE UPDATE ON items FOR EACH ROW EXECUTE FUNCTION touch()`,
				`DROP TRIGGER IF EXISTS touch ON items; DROP FUNCTION touch()`),
		}},
		"name longer than the rename leaves room for": {{
			addColumnMigration("01_add", "searches", "note"),
			createTableMigration("02_create", longTable),
			rawMigration("03_raw", `ALTER TABLE `+longTable+` ADD CONSTRAINT c CHECK (id > 0)`,
				`ALTER TABLE `+longTable+` DROP CONSTRAINT c`),
		}},
		"in place of another of the same name": {
			{createTableMigration("01_create", "items")},
			{{Name: "02_replace", Operations: migrations.Operations{
				&migrations.OpDropTable{Name: "items"},
				&migrations.OpCreateTable{Name: "items", Columns: []migrations.Column{{Name: "key", Type: "text", Pk: true}}},
			}}},
			{rawMigration("03_elsewhere", `ALTER TABLE searches ADD CONSTRAINT c CHECK (id > 0)`,
				`ALTER TABLE searches DROP CONSTRAINT c`)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
				ctx := context.Background()
				startLongNamesBoundary(t, mig)
				before := readCatalogState(t, mig, db)
				for _, train := range batches {
					contractTrain(t, mig, train)
				}

				_, err := mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
				require.NoError(t, err)
				completeRevert(t, mig)
				assert.Equal(t, before, readCatalogState(t, mig, db))
			})
		})
	}
}

// By the time the revert completes, "items" is the table 02_replace dropped.
func TestSealedRevertRefusesToChangeATableItReplaces(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]*migrations.Migration{
		"with raw SQL": rawMigration("03_change", `COMMENT ON TABLE public.items IS 'new'`,
			`COMMENT ON TABLE public.items IS NULL`),
		"with a typed operation": addColumnMigration("03_change", "items", "note"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
				ctx := context.Background()
				startLongNamesBoundary(t, mig)
				contractTrain(t, mig, []*migrations.Migration{createTableMigration("01_create", "items")})
				replace := createTableMigration("02_replace", "items")
				replace.Operations = append(migrations.Operations{&migrations.OpDropTable{Name: "items"}}, replace.Operations...)
				contractTrain(t, mig, []*migrations.Migration{replace})
				replaced := readCatalogState(t, mig, db)
				contractTrain(t, mig, []*migrations.Migration{change})
				contracted := readCatalogState(t, mig, db)

				want := migrations.InverseOnReplacedTableError{Name: "03_change", Table: "items", ReplacedBy: "02_replace"}
				_, err := mig.PreviewRevert(ctx, roll.WithRevertTo("01_create"))
				require.ErrorIs(t, err, want)
				_, err = mig.RevertSealed(ctx, "01_create", nil, roll.WithExpandOnly())
				require.ErrorIs(t, err, want)
				assert.Equal(t, contracted, readCatalogState(t, mig, db), "nothing may have started")

				// The way out the message names.
				_, err = mig.RevertSealed(ctx, "02_replace", nil)
				require.NoError(t, err)
				assert.Equal(t, replaced, readCatalogState(t, mig, db))
			})
		})
	}
}

// failingTrain's last inverses cannot contract until the table "blocker" is
// there: 02's while the queue drains, or 01's own, after it has drained.
func failingTrain(failing int) []*migrations.Migration {
	down := func(i int, stmt string) string {
		if i == failing {
			return `INSERT INTO blocker VALUES (1); ` + stmt
		}
		return stmt
	}
	return []*migrations.Migration{
		rawMigration("01_first", `CREATE TABLE first (id integer PRIMARY KEY)`, down(1, `DROP TABLE first`)),
		rawMigration("02_second", `CREATE TABLE second (id integer PRIMARY KEY)`, down(2, `DROP TABLE second`)),
		rawMigration("03_third", `CREATE TABLE third (id integer PRIMARY KEY)`, down(3, `DROP TABLE third`)),
	}
}

func TestSealedRevertThatFailedToCompleteIsFinishedNotRestarted(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		failing int
	}{
		{name: "draining the queue", failing: 2},
		{name: "draining the first of the queue", failing: 3},
		{name: "completing the last inverse", failing: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
				ctx := context.Background()
				startLongNamesBoundary(t, mig)
				before := readCatalogState(t, mig, db)
				contractTrain(t, mig, failingTrain(tc.failing))

				_, err := mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
				require.NoError(t, err)
				require.Error(t, mig.Complete(ctx))
				failed := readCatalogState(t, mig, db)

				// Neither a re-run nor a preview claims anything was reverted.
				_, err = mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
				require.ErrorContains(t, err, "run `pgroll complete` to finish it")
				_, err = mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
				require.ErrorContains(t, err, "Finish it with `pgroll complete`")
				_, err = mig.RevertSealed(ctx, "01_first", nil)
				require.ErrorContains(t, err, "run `pgroll complete` to finish it, then revert to \"01_first\"")
				_, err = mig.RevertSealed(ctx, longNamesBoundary, nil)
				require.ErrorContains(t, err, "fix the cause")
				assert.Equal(t, failed, readCatalogState(t, mig, db), "a refused re-run changes nothing")

				_, err = db.ExecContext(ctx, `CREATE TABLE public.blocker (id integer)`)
				require.NoError(t, err)
				plan, err := mig.RevertSealed(ctx, longNamesBoundary, nil)
				require.NoError(t, err)
				assert.ElementsMatch(t, []string{"01_first", "02_second", "03_third"}, plan.Targets)
				_, err = db.ExecContext(ctx, `DROP VIEW IF EXISTS "public_`+longNamesBoundary+`".blocker; DROP TABLE public.blocker`)
				require.NoError(t, err)
				assert.Equal(t, before, readCatalogState(t, mig, db))
			})
		})
	}
}

// Rolling back the last inverse of a revert that failed to complete leaves the
// oldest migration without one: the revert ends above it.
func TestSealedRevertRolledBackWhileContractingIsNotReportedAsReverted(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
		ctx := context.Background()
		startLongNamesBoundary(t, mig)
		contractTrain(t, mig, failingTrain(3))
		_, err := mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
		require.NoError(t, err)
		require.Error(t, mig.Complete(ctx))
		require.NoError(t, mig.Rollback(ctx))

		_, err = mig.RevertSealed(ctx, longNamesBoundary, nil)
		require.ErrorContains(t, err, `a revert to "01_first" is unfinished`)

		_, err = db.ExecContext(ctx, `CREATE TABLE public.blocker (id integer)`)
		require.NoError(t, err)
		_, _, err = mig.FinishContraction(ctx)
		require.NoError(t, err)
		finished, err := mig.FinishPendingSealedRevert(ctx)
		require.NoError(t, err)
		assert.Equal(t, "01_first", finished.Boundary)
		assert.Equal(t, []string{longNamesBoundary, "01_first"}, historyWithInverses(t, mig))

		_, err = mig.RevertSealed(ctx, longNamesBoundary, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{longNamesBoundary}, historyWithInverses(t, mig))
	})
}

func TestPreviewOfAResumedRevert(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
		ctx := context.Background()
		startLongNamesBoundary(t, mig)
		first, second := createdTableTrain()
		contractTrain(t, mig, first)
		contractTrain(t, mig, second)
		fresh, err := mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
		require.NoError(t, err)
		require.Empty(t, fresh.Resumes)

		plan, err := mig.PlanRevertSealed(ctx, longNamesBoundary)
		require.NoError(t, err)
		last := plan.Inverses[len(plan.Inverses)-1]
		for _, inv := range plan.Inverses[:3] {
			require.NoError(t, mig.Start(ctx, inv, backfill.NewConfig(), roll.WithoutVersionSchema(), roll.WithTrainTarget(last)))
			require.NoError(t, mig.Complete(ctx, roll.WithDeferComplete()))
		}
		partial := readCatalogState(t, mig, db)

		resumed, err := mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
		require.NoError(t, err)
		assert.Contains(t, resumed.Resumes, "3 partially-applied inverse migration(s)")
		resumed.Resumes = ""
		assert.Equal(t, fresh, resumed)

		_, err = mig.PreviewRevert(ctx)
		require.ErrorContains(t, err, "--to")
		assert.Equal(t, partial, readCatalogState(t, mig, db), "a preview changes nothing")
	})
}

// The preview refuses what the re-run would refuse once it has undone the
// inverse already started.
func TestPreviewOfAResumedRevertValidatesItsInverses(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, _ *sql.DB) {
		ctx := context.Background()
		startLongNamesBoundary(t, mig)
		rename := rawMigration("02_rename", `ALTER TABLE searches RENAME TO lookups`, `ALTER TABLE lookups RENAME TO searches`)
		contractTrain(t, mig, []*migrations.Migration{addColumnMigration("01_add", "searches", "note"), rename})

		require.NoError(t, mig.Start(ctx, &migrations.Migration{
			Name:       "revert_02_rename",
			RevertOf:   "02_rename",
			Operations: migrations.Operations{&migrations.OpRawSQL{Up: `ALTER TABLE lookups RENAME TO searches`, OnComplete: true}},
		}, backfill.NewConfig(), roll.WithoutVersionSchema()))
		require.NoError(t, mig.Complete(ctx, roll.WithDeferComplete()))

		var refusal migrations.InverseNotStartableError
		_, err := mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, "01_add", refusal.Name)
	})
}
