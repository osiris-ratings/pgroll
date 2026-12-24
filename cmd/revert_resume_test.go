// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xataio/pgroll/internal/testutils"
	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/roll"
)

// Resuming used to drop --expand-only, and so contracted under apps still
// pinned to the version schema being reverted.
func TestResumedRevertKeepsExpandOnly(t *testing.T) {
	t.Parallel()

	testutils.WithMigratorAndConnectionToContainer(t, func(m *roll.Roll, _ *sql.DB) {
		ctx := context.Background()
		createTable := func(name, table string) *migrations.Migration {
			return &migrations.Migration{
				Name: name,
				Operations: migrations.Operations{&migrations.OpRawSQL{
					Up:   "CREATE TABLE " + table + " (id integer PRIMARY KEY)",
					Down: "DROP TABLE " + table,
				}},
			}
		}
		for _, mig := range []*migrations.Migration{
			createTable("01_users", "users"), createTable("02_orders", "orders"), createTable("03_items", "items"),
		} {
			require.NoError(t, m.Start(ctx, mig, backfill.NewConfig()))
			require.NoError(t, m.Complete(ctx))
		}

		// Interrupt a revert to 01_users after its first inverse.
		plan, err := m.PlanRevertSealed(ctx, "01_users")
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx, plan.Inverses[0], backfill.NewConfig(),
			roll.WithoutVersionSchema(), roll.WithTrainTarget(plan.Inverses[1])))
		require.NoError(t, m.Complete(ctx, roll.WithDeferComplete()))

		handled, err := maybeResumeSealedRevert(ctx, m, "01_users", true, true)
		require.NoError(t, err)
		require.True(t, handled)

		versions, err := m.ExistingVersionSchemas(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{
			roll.VersionedSchemaName(m.Schema(), "01_users"),
			roll.VersionedSchemaName(m.Schema(), "03_items"),
		}, versions)

		require.NoError(t, m.Complete(ctx))
		require.NoError(t, finishPendingRevert(ctx, m))
		latest, err := m.State().LatestMigration(ctx, m.Schema())
		require.NoError(t, err)
		require.Equal(t, "01_users", *latest)
	})
}
