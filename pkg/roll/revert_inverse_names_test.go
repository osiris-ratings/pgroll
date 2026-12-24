// SPDX-License-Identifier: Apache-2.0

package roll_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xataio/pgroll/internal/testutils"
	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/roll"
)

const longNamesBoundary = "20261222180100_replicated_insert_conflict_triggers"

// longNamesTrain is a deployment whose names are legal on their own, two of
// them only without the "revert_" prefix, and share a prefix longer than what
// a shortened inverse name keeps.
func longNamesTrain() []*migrations.Migration {
	addColumn := func(name string) *migrations.OpAddColumn {
		return &migrations.OpAddColumn{
			Table:  "searches",
			Column: migrations.Column{Name: name, Type: "text", Nullable: true},
		}
	}
	return []*migrations.Migration{
		{
			Name: "20261223100370_watchlist_searches_additional_batches",
			Operations: migrations.Operations{&migrations.OpRawSQL{
				Up:   `CREATE TABLE batches (id integer PRIMARY KEY)`,
				Down: `DROP TABLE batches`,
			}},
		},
		{
			Name:       "20261223100370_watchlist_searches_additional_names",
			Operations: migrations.Operations{addColumn("additional_names")},
		},
		{
			Name:       "20261223100375_watchlist_searches_names_ct",
			Operations: migrations.Operations{addColumn("additional_names_ct")},
		},
		{
			Name: "20261223100380_watchlist_searches_names_check",
			Operations: migrations.Operations{&migrations.OpRawSQL{
				Up:   `ALTER TABLE searches ADD CONSTRAINT names_check CHECK (additional_names IS NULL OR q IS NOT NULL)`,
				Down: `ALTER TABLE searches DROP CONSTRAINT names_check`,
			}},
		},
	}
}

// databaseState is what a finished revert must put back.
type databaseState struct {
	Schema         string
	History        []string
	VersionSchemas []string
}

func readDatabaseState(t *testing.T, mig *roll.Roll) databaseState {
	t.Helper()
	ctx := context.Background()

	sch, err := mig.State().ReadSchema(ctx, cSchema)
	require.NoError(t, err)
	raw, err := json.Marshal(sch)
	require.NoError(t, err)

	versions, err := mig.ExistingVersionSchemas(ctx)
	require.NoError(t, err)
	return databaseState{Schema: string(raw), History: historyWithInverses(t, mig), VersionSchemas: versions}
}

func historyWithInverses(t *testing.T, mig *roll.Roll) []string {
	t.Helper()
	history, err := mig.State().SchemaHistoryWithInferred(context.Background(), cSchema)
	require.NoError(t, err)
	return historyNames(history)
}

func startLongNamesBoundary(t *testing.T, mig *roll.Roll) databaseState {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, mig.Start(ctx, &migrations.Migration{
		Name: longNamesBoundary,
		Operations: migrations.Operations{&migrations.OpRawSQL{
			Up:   `CREATE TABLE searches (id integer PRIMARY KEY, q text)`,
			Down: `DROP TABLE searches`,
		}},
	}, backfill.NewConfig()))
	require.NoError(t, mig.Complete(ctx))
	return readDatabaseState(t, mig)
}

func contractTrain(t *testing.T, mig *roll.Roll, train []*migrations.Migration) {
	t.Helper()
	applyDelayedContractionTrain(t, mig, train)
	_, _, err := mig.FinishContraction(context.Background())
	require.NoError(t, err)
}

// completeRevert does what `pgroll complete` does after an expand-only revert.
func completeRevert(t *testing.T, mig *roll.Roll) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, mig.Complete(ctx))
	finished, err := mig.FinishPendingSealedRevert(ctx)
	require.NoError(t, err)
	require.NotNil(t, finished)
	assert.Equal(t, longNamesBoundary, finished.Boundary)
}

func TestSealedRevertOfNamesTooLongForTheirInverse(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
		ctx := context.Background()
		before := startLongNamesBoundary(t, mig)
		train := longNamesTrain()
		contractTrain(t, mig, train)
		liveSchema := roll.VersionedSchemaName(cSchema, train[len(train)-1].Name)

		view, err := mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
		require.NoError(t, err)
		assert.Equal(t, len(train), view.Count)

		plan, err := mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
		require.NoError(t, err)
		require.Len(t, plan.Inverses, len(train))
		for _, inv := range plan.Inverses {
			assert.Equal(t, "revert_"+inv.RevertOf, inv.Name)
			assert.LessOrEqual(t, len(roll.VersionedSchemaName(cSchema, inv.VersionSchemaName())), migrations.MaxIdentifierLength)
		}
		assert.True(t, schemaExists(t, db, roll.VersionedSchemaName(cSchema, longNamesBoundary)))
		assert.True(t, schemaExists(t, db, liveSchema), "expand-only must not contract")

		completeRevert(t, mig)
		assert.Equal(t, before, readDatabaseState(t, mig))
	})
}

// A build without InverseVersionSchema gave inverses no version schema, so it
// ran the ones whose names fit and stopped at the first that did not. This
// starts the first inverses exactly as that build did, and checks that it
// would have stopped where the test does.
func TestSealedRevertResumesAfterAnInverseNameWasRefused(t *testing.T) {
	t.Parallel()

	for _, expandOnly := range []bool{true, false} {
		name := "in one step"
		if expandOnly {
			name = "expand-only, then complete"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, db *sql.DB) {
				ctx := context.Background()
				before := startLongNamesBoundary(t, mig)
				train := longNamesTrain()
				contractTrain(t, mig, train)
				liveSchema := roll.VersionedSchemaName(cSchema, train[len(train)-1].Name)

				plan, err := mig.PlanRevertSealed(ctx, longNamesBoundary)
				require.NoError(t, err)
				target := roll.WithTrainTarget(plan.Inverses[len(plan.Inverses)-1])
				for _, inv := range plan.Inverses[:3] {
					inv.VersionSchema = ""
				}
				for _, inv := range plan.Inverses[:2] {
					require.NoError(t, mig.Start(ctx, inv, backfill.NewConfig(), roll.WithoutVersionSchema(), target))
					require.NoError(t, mig.Complete(ctx, roll.WithDeferComplete()))
				}
				err = mig.Start(ctx, plan.Inverses[2], backfill.NewConfig(), roll.WithoutVersionSchema(), target)
				require.ErrorAs(t, err, &migrations.VersionSchemaNameTooLongError{})
				require.Len(t, historyWithInverses(t, mig), 1+len(train)+2)

				resume, err := mig.PendingSealedRevertResume(ctx)
				require.NoError(t, err)
				require.Contains(t, resume, "2 partially-applied inverse migration(s)")

				var opts []roll.SealedRevertOption
				if expandOnly {
					opts = append(opts, roll.WithExpandOnly())
				}
				resumed, err := mig.RevertSealed(ctx, longNamesBoundary, nil, opts...)
				require.NoError(t, err)
				require.Len(t, resumed.Targets, len(train), "the inverses already started must not become targets")

				if expandOnly {
					require.Len(t, historyWithInverses(t, mig), 1+2*len(train), "each migration has one inverse")
					assert.True(t, schemaExists(t, db, liveSchema), "expand-only must not contract")
					completeRevert(t, mig)
				}
				assert.Equal(t, before, readDatabaseState(t, mig))
			})
		})
	}
}

// The inverse of the raw rename waits for the contraction, so the inverse
// before it in history finds no table under the old name.
func TestSealedRevertRefusesAnUnstartableInverseBeforeStarting(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(mig *roll.Roll, _ *sql.DB) {
		ctx := context.Background()
		startLongNamesBoundary(t, mig)
		contractTrain(t, mig, []*migrations.Migration{
			{
				Name: "20261223100000_add_note",
				Operations: migrations.Operations{&migrations.OpAddColumn{
					Table:  "searches",
					Column: migrations.Column{Name: "note", Type: "text", Nullable: true},
				}},
			},
			{
				Name: "20261223100100_rename_searches",
				Operations: migrations.Operations{&migrations.OpRawSQL{
					Up:   `ALTER TABLE searches RENAME TO lookups`,
					Down: `ALTER TABLE lookups RENAME TO searches`,
				}},
			},
		})
		contracted := readDatabaseState(t, mig)

		var refusal migrations.InverseNotStartableError
		_, err := mig.PreviewRevert(ctx, roll.WithRevertTo(longNamesBoundary))
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, "20261223100000_add_note", refusal.Name)

		_, err = mig.RevertSealed(ctx, longNamesBoundary, nil, roll.WithExpandOnly())
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, contracted, readDatabaseState(t, mig), "nothing may have started")
	})
}
