// SPDX-License-Identifier: Apache-2.0

package roll

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/db"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/schema"
)

// rollbackCleanupTimeout caps best-effort cleanup when the parent context has
// already been cancelled (e.g. by SIGINT). A bounded fresh context lets us
// still attempt to drop the new version schema and clear the migration row
// before exiting, instead of leaving the run dirty for `pgroll rollback`.
const rollbackCleanupTimeout = 30 * time.Second

// rollbackContext returns a context appropriate for running cleanup after a
// failure. If the parent context is still alive (e.g. lock_timeout retry
// budget exhausted), it is returned as-is so the caller's deadline applies.
// If the parent has been cancelled (e.g. SIGINT), a fresh background context
// with rollbackCleanupTimeout is returned so the rollback can still complete.
func (m *Roll) rollbackContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent.Err() == nil {
		return parent, func() {}
	}
	m.logger.Info("parent context cancelled; running cleanup with fresh context",
		"timeout", rollbackCleanupTimeout.String())
	return context.WithTimeout(context.Background(), rollbackCleanupTimeout)
}

func (m *Roll) Validate(ctx context.Context, migration *migrations.Migration) error {
	if m.skipValidation {
		return nil
	}
	if err := m.validateStatic(migration); err != nil {
		return err
	}
	lastSchema, err := m.readSchemaWithDeferred(ctx)
	if err != nil {
		return err
	}
	// Set the migration's scope on the schema so any naming helpers
	// invoked during Validate (e.g. via sub-op Validate paths that call
	// table.AddColumn(temp_name, ...)) produce the right identifiers.
	lastSchema.MigrationScope = migrations.MigrationScopeFor(migration.Name)
	err = migration.Validate(ctx, lastSchema)
	if err != nil {
		return fmt.Errorf("migration '%s' is invalid: %w", migration.Name, err)
	}

	// Validate database-level preconditions (function_exists, type_exists)
	if err := migrations.ValidateDBPreconditions(ctx, migration.Preconditions, m.pgConn, m.schema); err != nil {
		return fmt.Errorf("migration '%s' is invalid: %w", migration.Name, err)
	}
	return nil
}

// validateStatic runs the part of Validate that needs nothing but the
// migration itself.
func (m *Roll) validateStatic(migration *migrations.Migration) error {
	if m.requireReversible {
		if err := migration.ValidateReversibility(); err != nil {
			return fmt.Errorf("migration '%s' is invalid: %w", migration.Name, err)
		}
	}
	return validateVersionSchemaName(m.schema, migration.VersionSchemaName())
}

// validateTarget refuses a migration the --target in effect does not select.
func (m *Roll) validateTarget(migration *migrations.Migration) error {
	if m.target == "" {
		return nil
	}
	if len(migration.Targets) == 0 {
		return fmt.Errorf("%w: migration %q must declare `targets` (--target %q is in effect)",
			ErrTargetRequired, migration.Name, m.target)
	}
	if !slices.Contains(migration.Targets, m.target) {
		return fmt.Errorf("%w: migration %q declares targets %v, which do not include %q",
			ErrWrongTarget, migration.Name, migration.Targets, m.target)
	}
	return nil
}

// readSchemaWithDeferred reads the physical schema, then replays the
// virtual-schema effects of every deferred-pending intermediate so callers
// see the schema state as it will exist after those completes drain.
//
// Two side effects matter:
//
//  1. Replay calls each deferred migration's op.Start against a FakeDB,
//     mutating the in-memory schema only. For example, a deferred
//     OpDropColumn flips Deleted=true on the column, and a deferred
//     OpAddColumn registers the new (still virtual) column under its real
//     name with the temp physical name.
//  2. The duplicate-cleanup loop removes physical-name-keyed entries that
//     read_schema returned for columns whose virtual name now differs from
//     the physical name. Without this, OpAddColumn-style temp columns
//     (`_pgroll_new_<col>`) would appear twice in the schema — once under
//     their physical name (from read_schema) and once under their real
//     name (from replay) — confusing both subsequent Validates and view
//     projection. Drain (which expects pre-rename temp names) reads the
//     raw schema directly via state.ReadSchema instead.
func (m *Roll) readSchemaWithDeferred(ctx context.Context) (*schema.Schema, error) {
	return m.readSchemaWithDeferredExcluding(ctx, "")
}

// readSchemaWithDeferredExcluding is readSchemaWithDeferred with one
// migration's Start excluded from the replay. Used by drainDeferredMigration
// when constructing that migration's own Complete actions: the construction
// needs to see the schema as it stands *before* this migration's Start ran,
// so duplicator-pattern Completes resolve column.Name to the source column
// (not the temp this migration installed). All *other* still-deferred
// migrations are replayed normally.
func (m *Roll) readSchemaWithDeferredExcluding(ctx context.Context, excludeMigration string) (*schema.Schema, error) {
	return m.readSchemaReplaying(ctx, excludeMigration, nil)
}

// readSchemaReplaying is readSchemaWithDeferredExcluding that also replays
// `leaf` after the deferred queue: the active migration, whose Start has run
// physically and whose Complete has not. That reproduces the schema the
// leaf's Start projected its version schema from (see liveProjection).
func (m *Roll) readSchemaReplaying(ctx context.Context, excludeMigration string, leaf *migrations.Migration) (*schema.Schema, error) {
	s, err := m.state.ReadSchema(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	return m.replayPending(ctx, s, []string{excludeMigration}, leaf)
}

// replayPending replays, over the physical schema s, every still-deferred
// Start except the excluded ones, then leaf's (see readSchemaReplaying).
func (m *Roll) replayPending(ctx context.Context, s *schema.Schema, exclude []string, leaf *migrations.Migration) (*schema.Schema, error) {
	deferred, err := m.state.DeferredCompletes(ctx, m.schema)
	if err != nil {
		return nil, fmt.Errorf("unable to query deferred completes: %w", err)
	}
	deferred = slices.DeleteFunc(deferred, func(dm *migrations.Migration) bool {
		return slices.Contains(exclude, dm.Name)
	})
	if leaf != nil && !slices.ContainsFunc(deferred, func(dm *migrations.Migration) bool { return dm.Name == leaf.Name }) {
		deferred = append(deferred, leaf)
	}
	if len(deferred) == 0 {
		return s, nil
	}

	// Reverse OpDropTable's soft-delete physical rename so its replay can
	// find the table to mark Deleted. OpDropTable.Start renames the table
	// to `_pgroll_del_<name>_<scope>` physically; read_schema returns it
	// under that physical key. Build a lookup of (scope -> set of orig
	// names that this migration soft-deleted), then for each migration's
	// soft-deletes, fold the physical entry back to the un-prefixed key
	// so the replay can find it.
	for _, dm := range deferred {
		dmScope := migrations.MigrationScopeFor(dm.Name)
		suffix := "_pgroll_del_"
		for k, t := range s.Tables {
			if t == nil {
				continue
			}
			// Look for `_pgroll_del_<orig>_<dmScope>` matching this
			// migration's scope; that's a table this dm soft-deleted.
			if !strings.HasPrefix(t.Name, suffix) {
				continue
			}
			rest := strings.TrimPrefix(t.Name, suffix)
			scopeTail := "_" + dmScope
			if !strings.HasSuffix(rest, scopeTail) {
				continue
			}
			orig := strings.TrimSuffix(rest, scopeTail)
			if _, exists := s.Tables[orig]; exists {
				continue
			}
			s.Tables[orig] = t
			delete(s.Tables, k)
		}
	}

	// Replay each deferred migration's Start with its own scope set on
	// the schema, so naming helpers inside op.Start produce identifiers
	// matching what's physically present in the database.
	for _, dm := range deferred {
		s.MigrationScope = migrations.MigrationScopeFor(dm.Name)
		if err := dm.UpdateVirtualSchema(ctx, s); err != nil {
			return nil, fmt.Errorf("unable to apply deferred virtual schema for %q: %w", dm.Name, err)
		}
	}
	// Reset to empty so subsequent helper calls don't accidentally use
	// a prior migration's scope. The caller (Roll.Start, drain, etc.) is
	// responsible for setting scope to the migration currently being
	// processed before invoking ops on the returned schema.
	s.MigrationScope = ""

	// The replay marks every table a deferred migration created as
	// CreatedInMigration, but those tables exist physically by now. Only the
	// migration being started may claim that, so an index on a table from an
	// earlier migration in the train is still built CONCURRENTLY.
	s.ClearCreatedInMigration()

	// Don't clean up physical-name-keyed Column entries even when a
	// virtual-keyed entry now references the same physical column. The
	// view-projection filter (skip `_pgroll_*` virtual keys in
	// ensureView) keeps internal columns out of user-facing views, and
	// OpDropConstraint / OpDropMultiColumnConstraint need to look the
	// column up by the physical name stored in the constraint's
	// Columns slice (which pg records based on the SQL the constraint
	// was created with — temp-named when an earlier deferred migration
	// added the constraint via duplicator).

	return s, nil
}

// validateVersionSchemaName rejects migrations whose computed version schema
// name (schema + "_" + versionName) would exceed Postgres' identifier length
// limit. Without this check, Postgres silently truncates the name on
// CREATE SCHEMA, leaving pgroll's metadata pointing at a name that no longer
// matches what's in information_schema.schemata.
func validateVersionSchemaName(schema, versionName string) error {
	computed := VersionedSchemaName(schema, versionName)
	if len(computed) > migrations.MaxIdentifierLength {
		return migrations.VersionSchemaNameTooLongError{
			Schema:       schema,
			VersionName:  versionName,
			ComputedName: computed,
			Max:          migrations.MaxIdentifierLength,
		}
	}
	return nil
}

// Start will apply the required changes to enable supporting the new schema version
func (m *Roll) Start(ctx context.Context, migration *migrations.Migration, cfg *backfill.Config, opts ...StartOption) error {
	var o startOptions
	for _, opt := range opts {
		opt(&o)
	}

	// Routing is enforced here, not only in the directory resolution, because
	// Start is reachable without it: `pgroll start ./migrations/04_etl.yaml`
	// names a single file and never consults resolveLocalSet. Without this,
	// `--target app` on an etl-routed file applies it to the application
	// database and exits 0 — the exact silent mis-routing the design exists to
	// prevent.
	if err := m.validateTarget(migration); err != nil {
		return err
	}

	// A baseline folds in every migration named at or before it, so one
	// started under such a name would be hidden the moment it was recorded,
	// and would put every migration already applied beneath the revert
	// floor. Inverse migrations are exempt: they are never folded.
	if migration.RevertOf == "" {
		baseline, err := m.state.LatestBaselineName(ctx, m.schema)
		if err != nil {
			return fmt.Errorf("failed to read the baseline: %w", err)
		}
		if baseline != "" && migration.Name <= baseline {
			return fmt.Errorf("%w: %q sorts at or before the baseline %q",
				ErrMigrationBelowBaseline, migration.Name, baseline)
		}
	}

	// Fail early if we have existing schema without migration history
	hasExistingSchema, err := m.state.HasExistingSchemaWithoutHistory(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("failed to check for existing schema: %w", err)
	}
	if hasExistingSchema {
		return ErrExistingSchemaWithoutHistory
	}

	if err := m.refuseBesideUnorderedTriggers(ctx); err != nil {
		return err
	}

	m.logger.LogMigrationStart(migration)

	if err := m.Validate(ctx, migration); err != nil {
		return err
	}

	if err := m.validateDependencies(ctx, migration, o.satisfiedDependencies); err != nil {
		return err
	}

	job, err := m.startDDLOperations(ctx, migration, &o)
	if err != nil {
		return err
	}

	// perform backfills for the tables that require it
	return m.performBackfills(ctx, job, cfg)
}

func (m *Roll) startDDLOperations(ctx context.Context, migration *migrations.Migration, o *startOptions) (*backfill.Job, error) {
	// check if there is an active migration, create one otherwise
	active, err := m.state.IsActiveMigrationPeriod(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	if active {
		return nil, fmt.Errorf("a migration for schema %q is already in progress", m.schema)
	}

	// create a new active migration (guaranteed to be unique by constraints)
	if err = m.state.Start(ctx, m.schema, migration); err != nil {
		return nil, fmt.Errorf("unable to start migration: %w", err)
	}

	// run any BeforeStartDDL hooks
	if m.migrationHooks.BeforeStartDDL != nil {
		if err := m.migrationHooks.BeforeStartDDL(m); err != nil {
			return nil, fmt.Errorf("failed to execute BeforeStartDDL hook: %w", err)
		}
	}

	// defer execution of any AfterStartDDL hooks
	if m.migrationHooks.AfterStartDDL != nil {
		defer m.migrationHooks.AfterStartDDL(m)
	}

	// Construct the full name of the version schema that will be created by this
	// migration. The version schema is created after operations have completed
	// but ops need to know the name in advance in order to construct backfill
	// triggers.
	versionSchemaName := VersionedSchemaName(m.schema, migration.VersionSchemaName())
	// An earlier migration of a train projects no schema of its own; the new
	// revision pins the train's last one. The train's triggers read it from
	// one function, so a Start that changes what the new revision pins (a
	// train resumed with a different last migration, or a migration started
	// alone on top of a train that stopped part-way) re-keys the triggers
	// already installed.
	followsTarget := o.trainTarget != nil
	if followsTarget {
		versionSchemaName = VersionedSchemaName(m.schema, o.trainTarget.VersionSchemaName())
	}
	if followsTarget || (!o.skipVersionSchema && !m.disableVersionSchemas) {
		retargeted, err := m.retargetTrain(ctx, versionSchemaName)
		if err != nil {
			return nil, err
		}
		followsTarget = followsTarget || retargeted
	}

	// Reread the latest schema as validation may have updated the schema object
	// in memory. Use the deferred-aware helper so this migration's operations
	// see the schema state implied by any pending intermediates' Starts —
	// otherwise an OpAddColumn intermediate whose Complete is deferred would
	// leave its column under the temp physical name (`_pgroll_new_<col>`),
	// invisible to subsequent ops looking it up by real name.
	newSchema, err := m.readSchemaWithDeferred(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to read schema: %w", err)
	}
	// Set the per-migration scope on the schema so naming helpers
	// (TemporaryName, TriggerFunctionName, NeedsBackfillColumnName, etc.)
	// produce identifiers that don't collide with concurrently-deferred
	// migrations.
	scope := migrations.MigrationScopeFor(migration.Name)
	newSchema.MigrationScope = scope

	// execute operations
	job := backfill.NewJob(m.schema, versionSchemaName, scope)
	unsealed, err := m.state.UnsealedMigrations(ctx, m.schema)
	if err != nil {
		return nil, fmt.Errorf("unable to read the migrations still expanded: %w", err)
	}
	job.Position = len(unsealed)
	if followsTarget {
		job.TargetFunction = backfill.TrainTargetFunction
	}
	for _, op := range migration.Operations {
		startOp, err := op.Start(ctx, m.logger, m.pgConn, newSchema)
		if err != nil {
			return nil, fmt.Errorf("unable to collect actions for start %q migration: %w", migration.Name, err)
		}
		if startOp == nil {
			continue
		}

		coordinator := migrations.NewCoordinator(startOp.Actions)
		if err := coordinator.Execute(ctx); err != nil {
			m.logger.LogRollbackOnFailure(fmt.Sprintf("start operation of %q failed: %v", migration.Name, err))
			cleanupCtx, cancel := m.rollbackContext(ctx)
			errRollback := m.Rollback(cleanupCtx)
			cancel()
			if errRollback != nil {
				return nil, errors.Join(
					fmt.Errorf("unable to execute start operation of %q: %w", migration.Name, err),
					fmt.Errorf("unable to roll back failed operation: %w", errRollback),
				)
			}
			return nil, fmt.Errorf("failed to start %q migration, changes rolled back: %w", migration.Name, err)
		}
		// refresh schema when the op is isolated and requires a refresh (for example raw sql)
		// we don't want to refresh the schema if the operation is not isolated as it would
		// override changes made by other operations
		if _, ok := op.(migrations.RequiresSchemaRefreshOperation); ok {
			if isolatedOp, ok := op.(migrations.IsolatedOperation); ok && isolatedOp.IsIsolated() {
				newSchema, err = m.readSchemaWithDeferred(ctx)
				if err != nil {
					return nil, fmt.Errorf("unable to refresh schema: %w", err)
				}
			}
		}
		if startOp.BackfillTask != nil {
			job.AddTask(startOp.BackfillTask)
		}
	}

	// The function exists only while a trigger reads it.
	if followsTarget && job.HasTriggers() {
		if err := m.setTrainTarget(ctx, versionSchemaName); err != nil {
			return nil, err
		}
	}

	// Create views for the new version unless either:
	//   - the Roll instance has version schemas globally disabled, or
	//   - this Start call passed WithoutVersionSchema (used by `pgroll
	//     migrate` for intermediate migrations to avoid projecting schemas
	//     that no apps will connect to and that would otherwise create view
	//     dependencies blocking destructive ops later in the batch).
	if !o.skipVersionSchema && !m.disableVersionSchemas {
		// newSchema already reflects deferred-pending mutations because every
		// schema read in this method goes through readSchemaWithDeferred — so
		// the projected views skip columns scheduled for deferred drops or
		// renames, which is what unblocks the drained DDL at final Complete.
		if err := m.ensureViews(ctx, newSchema, migration); err != nil {
			return nil, err
		}
	}

	return job, nil
}

func (m *Roll) ensureViews(ctx context.Context, schema *schema.Schema, mig *migrations.Migration) error {
	if err := validateVersionSchemaName(m.schema, mig.VersionSchemaName()); err != nil {
		return err
	}
	versionSchema := VersionedSchemaName(m.schema, mig.VersionSchemaName())
	_, err := m.pgConn.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", pq.QuoteIdentifier(versionSchema)))
	if err != nil {
		return err
	}

	// create views in the new schema
	for name, table := range schema.Tables {
		if table.Deleted {
			continue
		}
		// Defensive: skip tables whose physical name is a pgroll soft-delete
		// artifact. These are produced by OpDropTable.Start and persist
		// physically across deferred Completes; without this filter they'd
		// be projected as views and block their own drop at drain time.
		if strings.HasPrefix(table.Name, "_pgroll_del_") {
			continue
		}
		err = m.ensureView(ctx, mig.VersionSchemaName(), name, table)
		if err != nil {
			return fmt.Errorf("unable to create view: %w", err)
		}
	}

	m.logger.LogSchemaCreation(mig.VersionSchemaName(), versionSchema)

	return nil
}

// completeOptions holds options for the Complete method.
type completeOptions struct {
	skipSchemaDrop bool
	deferComplete  bool
}

// CompleteOption is a functional option for the Complete method.
type CompleteOption func(*completeOptions)

// WithSkipSchemaDrop returns a CompleteOption that skips dropping old version
// schemas during Complete. Retained for callers that want to run intermediate
// operations inline while preserving the previous-production version schema —
// fine for purely-additive batches but blocks destructive DDL via dependency
// errors. New `pgroll migrate` callers should prefer WithDeferComplete, which
// also defers the operations themselves.
func WithSkipSchemaDrop() CompleteOption {
	return func(o *completeOptions) { o.skipSchemaDrop = true }
}

// WithDeferComplete returns a CompleteOption that records the migration as
// logically done but queues its Complete operations for replay during the
// next non-deferred Complete. Used by `pgroll migrate` for intermediate
// migrations in a multi-migration batch.
//
// The replay window opens at the next non-deferred Complete *after* old
// version schemas are dropped, so destructive DDL (DROP COLUMN, RENAME
// COLUMN, drop-table, etc.) is no longer blocked by views in the
// previous-production version schema. This is what lets a weekly batched
// release contain mid-chain destructive migrations without getting stuck.
func WithDeferComplete() CompleteOption {
	return func(o *completeOptions) { o.deferComplete = true }
}

// Complete will update the database schema to match the current version
func (m *Roll) Complete(ctx context.Context, opts ...CompleteOption) (err error) {
	var o completeOptions
	for _, opt := range opts {
		opt(&o)
	}
	// get current ongoing migration
	migration, err := m.state.GetActiveMigration(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("unable to get active migration: %w", err)
	}

	m.logger.LogMigrationComplete(migration)

	// Deferred path: record the migration as logically done with its
	// Complete operations queued for replay during the next non-deferred
	// Complete. Skip everything else — no schema cleanup, no operation
	// execution. This is what `pgroll migrate` intermediates use so that
	// destructive DDL (DROP COLUMN, RENAME COLUMN, drop-table) doesn't run
	// while the previous-production version schema's views still reference
	// the affected objects. Replay happens at final Complete after those
	// schemas have been dropped.
	if o.deferComplete {
		if err := m.state.MarkCompleteDeferred(ctx, m.schema, migration.Name); err != nil {
			return fmt.Errorf("unable to mark migration as complete-deferred: %w", err)
		}
		m.logger.Info("complete deferred — operations will replay at next non-deferred Complete", "migration", migration.Name)
		return nil
	}

	// The live version schema is the active migration's: apps are pinned to
	// it. Contraction keeps it whole, whatever happens below. A contraction
	// an older binary, a crash or a kill left part-way may already have
	// dropped it, so put it back before anything else: apps recover now, not
	// after the drain. Then put back whatever a failure or cancel leaves
	// missing on the way out.
	var guard *liveGuard
	if !o.skipSchemaDrop && !m.disableVersionSchemas {
		guard = &liveGuard{live: migration, pendingLeaf: true}
		if _, err := m.restoreLiveViews(ctx, guard, false); err != nil {
			return fmt.Errorf("the live version schema %q is incomplete and could not be restored; "+
				"nothing was contracted: %w", guard.versionSchema(m), err)
		}
		defer func() {
			if err != nil {
				err = m.restoreAfterFailure(ctx, guard, err)
			}
		}()
	}

	// Drop every other version schema, keeping only the version being
	// completed. This must happen before the operations execute so views in
	// old schemas don't block DDL like DROP COLUMN. This is the single
	// cleanup point in pgroll's lifecycle: `pgroll migrate` accumulates
	// schemas without dropping anything; the final `Complete()` (whether
	// triggered by `--complete` on migrate or by a subsequent `pgroll
	// complete`) reaps every prior version. This avoids the heuristic-based
	// "originalVersion" detection that previously could drop a schema apps
	// were still connected to when pgroll's state had drifted from
	// production deployment.
	if !o.skipSchemaDrop && !m.disableVersionSchemas {
		if err := m.DropVersionSchemasExcept(ctx, migration.VersionSchemaName()); err != nil {
			return fmt.Errorf("unable to drop old version schemas: %w", err)
		}
	} else if o.skipSchemaDrop {
		m.logger.Info("skipping old version schema cleanup (deferred to next Complete)", "migration", migration.Name)
	}

	// Drain deferred Completes one migration at a time, in chain order.
	// Each iteration reads the schema fresh, constructs that migration's
	// Complete actions, executes them through their own Coordinator, and
	// clears the migration's complete_deferred flag. By the time
	// migration N's actions are constructed, migrations 1..N-1 have
	// physically applied — so N's op.Complete sees the post-prior-drain
	// state when looking up columns/constraints by name.
	//
	// This restores the per-migration Complete contract pgroll is built
	// around. The merged-Coordinator approach we used previously was
	// load-bearing only when the `_pgroll_needs_backfill` marker was
	// shared across migrations on the same table; with per-migration
	// namespacing each migration's marker is independent, so per-
	// migration drains compose without ordering dependencies.
	//
	// Failure semantics: if migration K's drain fails, the partial state
	// is exactly "1..K-1 fully drained, K still deferred, K+1..end still
	// deferred". The operator fixes the underlying issue and re-runs
	// `pgroll complete`; the retry resumes from K. Cleaner than the
	// merged version's "all-or-nothing" partial-execution.
	//
	// Skip the entire drain under WithSkipSchemaDrop — that path keeps
	// the prev-production schema around, which would block destructive
	// drained DDL with the same dependency error the deferral was set up
	// to avoid. Leave the queue for the next non-deferred Complete.
	// The live views stay in place through the drain: typed contractions
	// never touch what they reference, and onComplete raw SQL runs in place,
	// with the views checked and rebuilt after it (see drainDeferredMigration).
	if !o.skipSchemaDrop {
		queued, err := m.state.DeferredCompletes(ctx, m.schema)
		if err != nil {
			return fmt.Errorf("unable to query deferred completes: %w", err)
		}
		if len(queued) > 0 {
			m.logger.Info("draining deferred completes", "count", len(queued))

			// Seal at intent: stamp every done row sealed BEFORE the drain's
			// contraction DDL runs, so no crash window can leave a drained
			// row looking losslessly revertible. The active migration itself
			// is not yet done and is stamped by the post-Complete seal below.
			if _, err := m.state.MarkSealed(ctx, m.schema); err != nil {
				return err
			}

			for _, dm := range queued {
				if err := m.drainDeferredMigration(ctx, dm, guard); err != nil {
					return err
				}
			}
		}
	}

	// Read the current schema for the active migration's Complete. This must
	// go through readSchemaWithDeferred, exactly as Validate/Start do, not the
	// raw physical read: under the WithSkipSchemaDrop (additive) path above the
	// drain is skipped, so an earlier in-train migration's deferred rename has
	// neither been physically applied nor replayed. The raw physical schema is
	// still keyed by the pre-rename base-relation name, so an op that refers to
	// the table by its post-rename logical name (e.g. add_column on a renamed
	// table, same train) would not find it. Replaying the deferred renames here
	// keys the table under its logical name while leaving Table.Name as the
	// still-physical base relation — the same view op.Start operated on. In the
	// drain branch the queue was just emptied, so this is equivalent to the raw
	// read (readSchemaWithDeferred short-circuits when nothing is deferred).
	currentSchema, err := m.readSchemaWithDeferred(ctx)
	if err != nil {
		return fmt.Errorf("unable to read schema: %w", err)
	}
	if err := m.reviveFromSnapshot(ctx, migration, currentSchema, false); err != nil {
		return err
	}
	// Set the active migration's scope so its op.Complete naming helpers
	// match the identifiers installed by its earlier Start.
	currentSchema.MigrationScope = migrations.MigrationScopeFor(migration.Name)

	// run any BeforeCompleteDDL hooks
	if m.migrationHooks.BeforeCompleteDDL != nil {
		if err := m.migrationHooks.BeforeCompleteDDL(m); err != nil {
			return fmt.Errorf("failed to execute BeforeCompleteDDL hook: %w", err)
		}
	}

	// defer execution of any AfterCompleteDDL hooks
	if m.migrationHooks.AfterCompleteDDL != nil {
		defer m.migrationHooks.AfterCompleteDDL(m)
	}

	// execute the active migration's Complete operations
	refreshViews := false
	var actions []migrations.DBAction
	for _, op := range migration.Operations {
		opActions, err := op.Complete(m.logger, m.pgConn, currentSchema)
		if err != nil {
			return fmt.Errorf("unable to collect actions for complete operation: %w", err)
		}
		actions = append(actions, opActions...)

		if _, ok := op.(migrations.RequiresSchemaRefreshOperation); ok {
			refreshViews = true
		}
	}

	coordinator := migrations.NewCoordinator(actions)
	if err := coordinator.ExecuteWithRecovery(ctx, m.viewConflictRecovery(guard, migration)); err != nil {
		return fmt.Errorf("unable to execute complete operation: %w", err)
	}

	// Check the live views against the schema they now project, before the
	// migration is marked done, so a failure here leaves it active for a
	// retry. Missing views are always created; when raw SQL ran, views whose
	// columns changed under them are rebuilt too. A typed contraction leaves
	// the views valid (Postgres auto-follows the renames and never references
	// the dropped originals), so nothing is re-locked.
	if guard != nil {
		guard.pendingLeaf = false
		guard.rawRan = guard.rawRan || migration.CompleteRunsRawSQL()
		if _, err := m.restoreLiveViews(ctx, guard, refreshViews || guard.rawRan); err != nil {
			return fmt.Errorf("unable to restore live version schema: %w", err)
		}
	}

	// mark as completed
	err = m.state.Complete(ctx, m.schema, migration.Name)
	if err != nil {
		return fmt.Errorf("unable to complete migration: %w", err)
	}

	// A non-deferred Complete is a seal point: this migration's own
	// contraction ran, and the drain above flushed any queued deferred
	// completes (stamped sealed before the drain). This second stamp covers
	// the just-completed migration itself, which only became done at
	// state.Complete above. A crash between state.Complete and here leaves
	// it unsealed: if inline-class, it stays correctly revertible
	// (RevertStateApplied); if defer-class, the revert-window guard refuses
	// it and the next seal's strand-heal stamps it.
	if !o.skipSchemaDrop {
		if _, err := m.state.MarkSealed(ctx, m.schema); err != nil {
			return err
		}
		if err := m.dropTrainTargetIfUnused(ctx); err != nil {
			return err
		}
	}

	m.logger.LogMigrationComplete(migration)

	return nil
}

// setTrainTarget points the train's triggers at versionSchema. Every role
// that writes a table calls the function through the table's triggers.
func (m *Roll) setTrainTarget(ctx context.Context, versionSchema string) error {
	function := pq.QuoteIdentifier(m.schema) + "." + pq.QuoteIdentifier(backfill.TrainTargetFunction)
	for _, stmt := range []string{
		fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS text LANGUAGE sql STABLE AS %s",
			function, pq.QuoteLiteral("SELECT "+pq.QuoteLiteral(versionSchema)+"::text")),
		fmt.Sprintf("GRANT EXECUTE ON FUNCTION %s() TO PUBLIC", function),
	} {
		if _, err := m.pgConn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("unable to set the train's target schema: %w", err)
		}
	}
	return nil
}

// retargetTrain points a train's remaining triggers at versionSchema, and
// reports whether a train with triggers is in flight.
func (m *Roll) retargetTrain(ctx context.Context, versionSchema string) (bool, error) {
	exists, err := m.queryBool(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND p.proname = $2)`,
		m.schema, backfill.TrainTargetFunction)
	if err != nil || !exists {
		return false, err
	}
	return true, m.setTrainTarget(ctx, versionSchema)
}

// PinnedTrainTarget returns the version schema the installed triggers of a
// train follow, when that schema exists: sessions on it are the ones the
// triggers take for the new revision. It returns "" when no train's triggers
// are installed or the schema they follow was never projected.
func (m *Roll) PinnedTrainTarget(ctx context.Context) (string, error) {
	installed, err := m.queryBool(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND p.proname = $2)`,
		m.schema, backfill.TrainTargetFunction)
	if err != nil || !installed {
		return "", err
	}
	// The name comes back only when a schema of that name exists.
	rows, err := m.pgConn.QueryContext(ctx, fmt.Sprintf(
		"SELECT nspname FROM pg_namespace WHERE nspname = %s.%s()",
		pq.QuoteIdentifier(m.schema), pq.QuoteIdentifier(backfill.TrainTargetFunction),
	))
	if err != nil {
		return "", fmt.Errorf("unable to read the train's target: %w", err)
	}
	defer rows.Close()
	var name string
	if rows.Next() {
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
	}
	return name, rows.Err()
}

// dropTrainTargetIfUnused removes the train's target function once no
// trigger function is left to call it.
func (m *Roll) dropTrainTargetIfUnused(ctx context.Context) error {
	inUse, err := m.hasTriggerFunctions(ctx)
	if err != nil || inUse {
		return err
	}
	_, err = m.pgConn.ExecContext(ctx, fmt.Sprintf("DROP FUNCTION IF EXISTS %s.%s()",
		pq.QuoteIdentifier(m.schema), pq.QuoteIdentifier(backfill.TrainTargetFunction)))
	return err
}

// ErrUnorderedTriggers is returned by Start when triggers an earlier build
// of pgroll installed are still in place.
var ErrUnorderedTriggers = errors.New("triggers installed by an earlier pgroll build are still in place")

// refuseBesideUnorderedTriggers refuses a Start while a trigger named the
// way earlier builds named them (after its function) is installed. A new
// migration's triggers are named for their place in the train, and the two
// kinds of name do not sort into the order a write must cross them in.
func (m *Roll) refuseBesideUnorderedTriggers(ctx context.Context) error {
	rows, err := m.pgConn.QueryContext(ctx, `
		SELECT t.tgname || ' on ' || c.relname
		FROM pg_trigger t
		JOIN pg_proc p ON p.oid = t.tgfoid
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		AND NOT t.tgisinternal
		AND p.proname LIKE '\_pgroll\_trigger\_%'
		AND t.tgname !~ '^_pgroll_trigger_[az][0-9]{4}_[0-9]{3}_[0-9a-f]{16}$'
		ORDER BY 1
		LIMIT 1`, m.schema)
	if err != nil {
		return fmt.Errorf("unable to look for triggers of an earlier build: %w", err)
	}
	defer rows.Close()

	var found sql.NullString
	if err := db.ScanFirstValue(rows, &found); err != nil {
		return fmt.Errorf("unable to look for triggers of an earlier build: %w", err)
	}
	if !found.Valid {
		return nil
	}
	return fmt.Errorf(
		"%w: %s. Finish the deployment that installed it with `pgroll complete`, or undo it with "+
			"`pgroll revert`, before starting a migration with this build; a train that stopped "+
			"part-way is resumed with the build that started it",
		ErrUnorderedTriggers, found.String,
	)
}

// hasTriggerFunctions reports whether any migration's trigger function is
// installed in the schema.
func (m *Roll) hasTriggerFunctions(ctx context.Context) (bool, error) {
	// A function no trigger calls cannot fire, whoever left it behind.
	return m.queryBool(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger t
			JOIN pg_proc p ON p.oid = t.tgfoid
			JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = $1 AND p.proname LIKE '\_pgroll\_trigger\_%' AND NOT t.tgisinternal)`,
		m.schema)
}

// Rollback will revert the changes made by the migration
func (m *Roll) Rollback(ctx context.Context) error {
	// get current ongoing migration
	migration, err := m.state.GetActiveMigration(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("unable to get active migration: %w", err)
	}

	m.logger.LogMigrationRollback(migration)

	// get the name of the previous migration
	previousMigration, err := m.state.PreviousMigration(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("unable to get name of previous version: %w", err)
	}

	if err := m.rollbackExpandPhase(ctx, migration, previousMigration); err != nil {
		return err
	}

	// roll back the migration
	err = m.state.Rollback(ctx, m.schema, migration.Name)
	if err != nil {
		return fmt.Errorf("unable to rollback migration: %w", err)
	}

	m.logger.LogMigrationRollbackComplete(migration)

	return m.dropTrainTargetIfUnused(ctx)
}

// dropVersionSchema deletes the migration's version schema and its views, if
// they exist.
func (m *Roll) dropVersionSchema(ctx context.Context, migration *migrations.Migration) error {
	versionSchema := VersionedSchemaName(m.schema, migration.VersionSchemaName())
	_, err := m.pgConn.ExecContext(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pq.QuoteIdentifier(versionSchema)))
	if err != nil {
		return err
	}

	m.logger.LogSchemaDeletion(migration.Name, versionSchema)
	return nil
}

// rollbackExpandPhase reverts a migration that is still in its expand phase
// (in-progress or complete-deferred): drops its version schema, rebuilds the
// schema state its Start ran against (parent snapshot + virtual replay of
// its own Start), and runs each operation's Rollback in reverse order.
func (m *Roll) rollbackExpandPhase(ctx context.Context, migration *migrations.Migration, parent *string) error {
	// delete the schema and views for the new version
	if err := m.dropVersionSchema(ctx, migration); err != nil {
		return err
	}

	// get the schema after the parent migration was applied
	schema := schema.New()
	if parent != nil {
		var err error
		schema, err = m.state.SchemaAfterMigration(ctx, m.schema, *parent)
		if err != nil {
			return fmt.Errorf("unable to read schema: %w", err)
		}
	}

	// The parent snapshot (resulting_schema) is a raw physical read, so it is
	// keyed by pre-rename base-relation names. Re-key it into the logical view
	// by replaying the still-deferred ancestor renames, so this migration's
	// ops (replayed next) resolve their post-rename logical table/column names.
	// Renames are the only deferred effect the physical snapshot lacks in a way
	// that breaks name resolution — non-rename deferred artifacts (temp
	// columns, triggers) are already physically present in the snapshot and
	// must NOT be re-applied.
	if err := m.applyDeferredRenames(ctx, schema, migration.Name); err != nil {
		return err
	}

	// Set the migration's scope so naming helpers in op.Start (replayed
	// here via UpdateVirtualSchema) and op.Rollback produce identifiers
	// matching the physical artifacts installed during Start.
	schema.MigrationScope = migrations.MigrationScopeFor(migration.Name)

	// update the in-memory schema with the results of applying the migration
	if err := migration.UpdateVirtualSchema(ctx, schema); err != nil {
		return fmt.Errorf("unable to replay changes to in-memory schema: %w", err)
	}

	return m.rollbackOperations(ctx, migration, schema)
}

// applyDeferredRenames re-keys s by replaying the rename operations
// (OpRenameTable / OpRenameColumn) of every still-deferred migration except
// `exclude`, in apply order. It transforms the raw physical parent snapshot
// used by rollbackExpandPhase into the logical view a later op expects: within
// one unsealed train a deferred rename is not physically applied until seal, so
// the physical read is still keyed by the pre-rename name while the migration
// being reverted refers to the table by its post-rename logical name.
//
// Only renames are replayed: they are the sole deferred effect that changes the
// schema's table/column keys, and every other deferred artifact is already
// present in the physical snapshot (re-applying a full Start would double-add
// it). `exclude` is the migration currently being reverted — its own Start,
// including any intra-migration rename, is replayed separately by the caller
// via UpdateVirtualSchema, so replaying it here too would double-apply it.
//
// When nothing is deferred (the common non-train revert) this is a no-op and
// the snapshot is used unchanged.
func (m *Roll) applyDeferredRenames(ctx context.Context, s *schema.Schema, exclude string) error {
	deferred, err := m.state.DeferredCompletes(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("unable to query deferred completes: %w", err)
	}

	fake := &db.FakeDB{}
	for _, dm := range deferred {
		if dm.Name == exclude {
			continue
		}
		// Rename Start uses no naming helpers, but set the scope per migration
		// to match readSchemaWithDeferred's discipline.
		s.MigrationScope = migrations.MigrationScopeFor(dm.Name)
		for _, op := range dm.Operations {
			switch op.(type) {
			case *migrations.OpRenameTable, *migrations.OpRenameColumn:
				if _, err := op.Start(ctx, migrations.NewNoopLogger(), fake, s); err != nil {
					return fmt.Errorf("unable to replay deferred rename from %q: %w", dm.Name, err)
				}
			}
		}
	}
	// Reset so the caller's explicit scope assignment is the source of truth.
	s.MigrationScope = ""
	return nil
}

// rollbackOperations runs each operation's Rollback in reverse order against
// the given schema.
func (m *Roll) rollbackOperations(ctx context.Context, migration *migrations.Migration, schema *schema.Schema) error {
	for i := len(migration.Operations) - 1; i >= 0; i-- {
		actions, err := migration.Operations[i].Rollback(m.logger, m.pgConn, schema)
		if err != nil {
			return fmt.Errorf("unable to collect actions for rollback operation: %w", err)
		}
		coordinator := migrations.NewCoordinator(actions)
		if err := coordinator.Execute(ctx); err != nil {
			return fmt.Errorf("unable to execute rollback operation: %w", err)
		}
	}
	return nil
}

// create view creates a view for the new version of the schema
func (m *Roll) ensureView(ctx context.Context, version, name string, table *schema.Table) error {
	stmts := m.viewStatements(version, name, table)
	return m.pgConn.WithRetryableTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// viewStatements returns the statements that (re)create one table's view in
// a version schema: drop, create, then each column default. Run them in one
// transaction.
func (m *Roll) viewStatements(version, name string, table *schema.Table) []string {
	columns := make([]string, 0, len(table.Columns))
	defaults := make(map[string]string, len(table.Columns))
	for k, v := range table.Columns {
		if v.Deleted {
			continue
		}
		// Skip columns whose user-facing name is a pgroll-internal artifact
		// — specifically the shared `_pgroll_needs_backfill` marker that
		// surfaces in read_schema while a migration with a backfill trigger
		// is in flight. Without this filter, a deferred migration's view
		// would project the marker and create a pg_rewrite dependency that
		// blocks the drained Complete from dropping the column.
		//
		// Only filter on the virtual key. A column with a temp physical
		// name (e.g. `_pgroll_new_<col>` from an in-flight OpAddColumn) is
		// still a valid user-facing column under its real virtual name —
		// the projection `_pgroll_new_X AS X` is correct and load-bearing.
		if strings.HasPrefix(k, "_pgroll_") {
			continue
		}
		columns = append(columns, fmt.Sprintf("%s AS %s", pq.QuoteIdentifier(v.Name), pq.QuoteIdentifier(k)))
		if v.Default != nil {
			defaults[k] = *v.Default
		}
	}

	// Create view with security_invoker option for PG 15+
	//
	// This ensures that any row level security permissions on the underlying
	// table are respected. `security_invoker` views are not supported in PG 14
	// and below.
	withOptions := ""
	if m.PGVersion() >= PGVersion15 {
		withOptions = "WITH (security_invoker = true)"
	}

	// Build the DROP + CREATE + per-column-default statements. Each is its
	// own statement (not chained with `;`) so the surrounding transaction is
	// owned by Go's `*sql.Tx` rather than an in-string BEGIN/COMMIT pair:
	// a `lock_timeout` (55P03) mid-string would otherwise abort the
	// implicit transaction and leave the pooled connection in
	// "transaction aborted" state, so RDB's retry would re-send the same
	// string into a poisoned session and get `25P02` on every subsequent
	// statement (which isn't 55P03, so the retry loop bails after one
	// attempt). WithRetryableTransaction rolls back on failure and opens a
	// fresh tx for each retry, letting the configured retry budget actually
	// work under view-projection lock contention.
	schemaName := VersionedSchemaName(m.schema, version)
	dropViewSQL := fmt.Sprintf("DROP VIEW IF EXISTS %s.%s",
		pq.QuoteIdentifier(schemaName),
		pq.QuoteIdentifier(name))

	createViewSQL := fmt.Sprintf("CREATE VIEW %s.%s %s AS SELECT %s FROM %s",
		pq.QuoteIdentifier(schemaName),
		pq.QuoteIdentifier(name),
		withOptions,
		strings.Join(columns, ","),
		pq.QuoteIdentifier(table.Name))

	setDefaultSQLs := make([]string, 0, len(defaults))
	for column, defaultVal := range defaults {
		setDefaultSQLs = append(setDefaultSQLs, fmt.Sprintf(
			"ALTER VIEW %s.%s ALTER %s SET DEFAULT %s",
			pq.QuoteIdentifier(schemaName),
			pq.QuoteIdentifier(name),
			pq.QuoteIdentifier(column),
			defaultVal,
		))
	}

	return append([]string{dropViewSQL, createViewSQL}, setDefaultSQLs...)
}

func (m *Roll) performBackfills(ctx context.Context, job *backfill.Job, cfg *backfill.Config) error {
	// Inject the Roll's logger so backfill progress events surface to the
	// operator without requiring callers of NewConfig to opt in.
	backfill.WithLogger(m.logger)(cfg)

	bf := backfill.New(m.pgConn, cfg, job.MigrationScope())

	// A trigger that fails to install would leave the duplicate unsynced with
	// the column apps write, and contraction would then swap stale data in.
	if err := bf.CreateTriggers(ctx, job); err != nil {
		m.logger.LogRollbackOnFailure(fmt.Sprintf("creating backfill triggers failed: %v", err))
		cleanupCtx, cancel := m.rollbackContext(ctx)
		errRollback := m.Rollback(cleanupCtx)
		cancel()
		return errors.Join(fmt.Errorf("unable to create backfill triggers: %w", err), errRollback)
	}

	for _, table := range job.Tables {
		m.logger.LogBackfillStart(table.Name)

		if err := bf.Start(ctx, table); err != nil {
			m.logger.LogRollbackOnFailure(fmt.Sprintf("backfill of table %q failed: %v", table.Name, err))
			cleanupCtx, cancel := m.rollbackContext(ctx)
			errRollback := m.Rollback(cleanupCtx)
			cancel()

			return errors.Join(
				fmt.Errorf("unable to backfill table %q: %w", table.Name, err),
				errRollback,
			)
		}

		m.logger.LogBackfillComplete(table.Name)
	}

	return nil
}

// drainDeferredMigration runs a single deferred migration's Complete
// actions through its own Coordinator and clears the complete_deferred
// flag on success. Uses raw physical schema state — no deferred-replay.
//
// With iterative drain, prior deferred migrations have *physically*
// applied their Completes by the time this migration's Complete is
// constructed, so reading the physical schema captures their effects
// directly. We deliberately don't replay later still-deferred
// migrations' Starts: those replays would clobber the schema this
// migration's `op.Complete` reads from (e.g. a later migration's
// AddColumn replay overwrites Columns[X].Name to the later migration's
// temp, hiding the user-facing physical name this Complete needs to
// drop).
//
// We also don't replay this migration's own Start: same reason —
// duplicator-pattern Completes resolve `column.Name` to derive the
// source column to drop, and the own-Start replay would install this
// migration's *own* temp name there, pointing the action at the wrong
// column.
//
// Sets the per-migration scope on the schema so naming helpers in
// `op.Complete` produce identifiers that match what's physically present
// (the temp/trigger/marker names installed by the same migration's
// earlier Start).
//
// With a guard, the live views are checked once a migration with raw SQL has
// drained: missing views are created and views whose columns changed under
// it are rebuilt.
func (m *Roll) drainDeferredMigration(ctx context.Context, dm *migrations.Migration, guard *liveGuard) error {
	if err := m.applyDeferredComplete(ctx, dm, guard); err != nil {
		return err
	}

	if err := m.state.ClearCompleteDeferred(ctx, m.schema, dm.Name); err != nil {
		return fmt.Errorf("unable to clear complete_deferred for %q: %w", dm.Name, err)
	}
	m.logger.Info("drained deferred complete", "migration", dm.Name)

	if guard != nil && dm.CompleteRunsRawSQL() {
		if _, err := m.restoreLiveViews(ctx, guard, true); err != nil {
			return fmt.Errorf("unable to restore live version schema after %q: %w", dm.Name, err)
		}
	}
	return nil
}

// applyDeferredComplete constructs and executes a deferred migration's
// Complete actions against the current physical schema, without clearing
// its complete_deferred flag. Callers that need to order other durable
// steps before the flag clears (see FinishContraction) use this
// directly; everyone else uses drainDeferredMigration. With a guard, raw SQL a
// live view blocks runs in a transaction around the blocking views (see
// viewConflictRecovery).
func (m *Roll) applyDeferredComplete(ctx context.Context, dm *migrations.Migration, guard *liveGuard) error {
	drainSchema, err := m.state.ReadSchema(ctx, m.schema)
	if err != nil {
		return fmt.Errorf("unable to read schema for deferred complete %q: %w", dm.Name, err)
	}
	if err := m.reviveFromSnapshot(ctx, dm, drainSchema, false); err != nil {
		return err
	}
	drainSchema.MigrationScope = migrations.MigrationScopeFor(dm.Name)

	var actions []migrations.DBAction
	for _, op := range dm.Operations {
		opActions, err := op.Complete(m.logger, m.pgConn, drainSchema)
		if err != nil {
			return fmt.Errorf("unable to collect actions for deferred complete %q: %w", dm.Name, err)
		}
		actions = append(actions, opActions...)
	}

	coord := migrations.NewCoordinator(actions)
	if guard != nil && dm.CompleteRunsRawSQL() {
		guard.rawRan = true
	}
	if err := coord.ExecuteWithRecovery(ctx, m.viewConflictRecovery(guard, dm)); err != nil {
		return fmt.Errorf("unable to execute deferred complete %q: %w", dm.Name, err)
	}

	return nil
}

// ExistingVersionSchemas returns the names of all version schemas that
// currently exist for the Roll's underlying schema, ordered ascending by
// schema name. Version schemas are identified by their prefix
// (schema + "_"). Useful for pre-flight diagnostics — operators want to
// see exactly which schemas exist before a migrate run begins.
func (m *Roll) ExistingVersionSchemas(ctx context.Context) ([]string, error) {
	prefix := m.schema + "_"
	rows, err := m.pgConn.QueryContext(ctx,
		"SELECT schema_name FROM information_schema.schemata WHERE schema_name LIKE $1 ORDER BY schema_name",
		prefix+"%")
	if err != nil {
		return nil, fmt.Errorf("unable to list version schemas: %w", err)
	}
	defer rows.Close()

	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("unable to scan schema name: %w", err)
		}
		schemas = append(schemas, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating version schemas: %w", err)
	}
	return schemas, nil
}

// HasPendingBackfill reports whether the named migration has an unfinished
// backfill: any row still carrying its `_pgroll_needs_backfill_<scope>`
// marker set to true. Start projects a migration's version schema *before*
// running its backfill, so the presence of a version schema alone does not
// prove the expand is fully materialized — a Start killed mid-backfill
// leaves the schema in place with rows still flagged. Callers deciding
// whether an active migration is safely "awaiting complete" (versus
// genuinely interrupted) must consult this so they never treat a partial
// backfill as done.
//
// The marker column lives on the physical base tables in m.schema and is
// added `DEFAULT true`, flipped to false per row as the batcher processes
// it, and dropped at Complete. A migration that needs no backfill never has
// the column, which reads here as "nothing pending" — correct, since there
// is nothing to finish.
func (m *Roll) HasPendingBackfill(ctx context.Context, migrationName string) (bool, error) {
	markerCol := backfill.NeedsBackfillColumnName(migrations.MigrationScopeFor(migrationName))

	// Base tables in the physical schema that still carry this migration's
	// marker column. information_schema already restricts to relations the
	// current role can see; we further pin to ordinary tables in m.schema.
	rows, err := m.pgConn.QueryContext(ctx,
		`SELECT table_name FROM information_schema.columns
		 WHERE table_schema = $1 AND column_name = $2`,
		m.schema, markerCol)
	if err != nil {
		return false, fmt.Errorf("listing tables with backfill marker %q: %w", markerCol, err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return false, fmt.Errorf("scanning marker table name: %w", err)
		}
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterating marker tables: %w", err)
	}

	for _, t := range tables {
		q := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM %s.%s WHERE %s IS TRUE)",
			pq.QuoteIdentifier(m.schema), pq.QuoteIdentifier(t), pq.QuoteIdentifier(markerCol))
		pending, err := m.queryBool(ctx, q)
		if err != nil {
			return false, fmt.Errorf("checking pending backfill on %q: %w", t, err)
		}
		if pending {
			return true, nil
		}
	}
	return false, nil
}

// queryBool runs a query expected to return a single boolean and returns it.
func (m *Roll) queryBool(ctx context.Context, query string, args ...interface{}) (bool, error) {
	rows, err := m.pgConn.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var b bool
	if rows.Next() {
		if err := rows.Scan(&b); err != nil {
			return false, err
		}
	}
	return b, rows.Err()
}

// DropVersionSchemasExcept drops all version schemas for the given schema
// except those whose version name is in the keep list. Version schemas are
// identified by their prefix (schema + "_"). Strict: a drop blocked by
// another backend's lock (after the lock-retry budget is exhausted) aborts
// the call, naming the blocking sessions — a held lock on a retiring schema
// means something is still reading a projection this deployment is dropping,
// and the operator must repin the straggler and re-run.
func (m *Roll) DropVersionSchemasExcept(ctx context.Context, keep ...string) error {
	keepSet := make(map[string]bool, len(keep))
	for _, k := range keep {
		keepSet[VersionedSchemaName(m.schema, k)] = true
	}

	prefix := m.schema + "_"
	rows, err := m.pgConn.QueryContext(ctx,
		"SELECT schema_name FROM information_schema.schemata WHERE schema_name LIKE $1 ORDER BY schema_name",
		prefix+"%")
	if err != nil {
		return fmt.Errorf("unable to list version schemas: %w", err)
	}
	defer rows.Close()

	var toDrop []string
	for rows.Next() {
		var schemaName string
		if err := rows.Scan(&schemaName); err != nil {
			return fmt.Errorf("unable to scan schema name: %w", err)
		}
		if !keepSet[schemaName] {
			toDrop = append(toDrop, schemaName)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating version schemas: %w", err)
	}

	if len(toDrop) == 0 {
		m.logger.Info("schema cleanup: no old version schemas to drop")
	} else {
		m.logger.Info("schema cleanup: dropping old version schemas", "count", len(toDrop))
	}

	for _, s := range toDrop {
		m.logger.Info("schema cleanup: dropping schema", "schema", s)
		_, err := m.pgConn.ExecContext(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pq.QuoteIdentifier(s)))
		if err != nil {
			if isLockNotAvailable(err) {
				return fmt.Errorf("unable to drop version schema %q "+
					"(apps still reading it must move off it first); blocked by:%s: %w",
					s, m.schemaLockHolders(ctx, s), err)
			}
			return fmt.Errorf("unable to drop version schema %q: %w", s, err)
		}
	}

	return nil
}

// schemaLockHolders reports, best effort, the backends holding locks on objects
// inside the given (already schema-qualified) version schema — i.e. the
// sessions blocking its drop. Returns "" when nothing useful is available;
// diagnostics must never mask the original error. Mirrors
// snapshotHolderDiagnostics in pkg/migrations.
func (m *Roll) schemaLockHolders(ctx context.Context, versionedSchema string) string {
	rows, err := m.pgConn.QueryContext(ctx, `SELECT
			a.pid,
			coalesce(nullif(a.application_name, ''), a.backend_type) AS source,
			coalesce(host(a.client_addr), '-') AS client,
			a.state,
			coalesce((clock_timestamp() - a.xact_start)::text, '-') AS xact_age,
			c.relname,
			l.mode,
			left(coalesce(a.query, ''), 120) AS query
		FROM pg_catalog.pg_locks l
		JOIN pg_catalog.pg_class c ON c.oid = l.relation
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
		WHERE n.nspname = $1
			AND a.pid <> pg_catalog.pg_backend_pid()
		ORDER BY a.xact_start
		LIMIT 10`, versionedSchema)
	if err != nil || rows == nil {
		return ""
	}
	defer rows.Close()

	var sb strings.Builder
	for rows.Next() {
		var (
			pid                                          int
			source, client, state, age, relname, mode, q string
		)
		if rows.Scan(&pid, &source, &client, &state, &age, &relname, &mode, &q) != nil {
			return ""
		}
		fmt.Fprintf(&sb, "\n  pid=%d source=%s client=%s state=%q xact_age=%s relation=%s mode=%s query=%q",
			pid, source, client, state, age, relname, mode, q)
	}
	if rows.Err() != nil || sb.Len() == 0 {
		return ""
	}
	return sb.String()
}

// isLockNotAvailable reports whether err is a Postgres lock_not_available
// (SQLSTATE 55P03) — a lock_timeout that fired after the retry budget in
// pkg/db was exhausted. Duplicated from pkg/db's unexported predicate to keep
// that package's internals unexported.
func isLockNotAvailable(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "55P03"
}

func VersionedSchemaName(schema string, version string) string {
	return schema + "_" + version
}
