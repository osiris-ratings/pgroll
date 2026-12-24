// SPDX-License-Identifier: Apache-2.0

package roll

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xataio/pgroll/pkg/migrations"
)

func TestValidateInversesRefusesWhatStartWould(t *testing.T) {
	t.Parallel()

	inverse := func() *migrations.Migration {
		return &migrations.Migration{
			Name:       "revert_01_create",
			RevertOf:   "01_create",
			Operations: migrations.Operations{&migrations.OpRawSQL{Up: "SELECT 1", OnComplete: true}},
		}
	}

	t.Run("a startable inverse passes", func(t *testing.T) {
		m := &Roll{schema: "public", requireReversible: true}
		require.NoError(t, m.validateInverses(context.Background(), []*migrations.Migration{inverse()}, false))
	})

	t.Run("a version schema name over the limit", func(t *testing.T) {
		m := &Roll{schema: "public"}
		inv := inverse()
		inv.VersionSchema = strings.Repeat("x", 57)
		err := m.validateInverses(context.Background(), []*migrations.Migration{inverse(), inv}, false)
		require.ErrorAs(t, err, &migrations.VersionSchemaNameTooLongError{})
		assert.Equal(t, "inverse unavailable", classifyBlockedReason(err))
	})

	t.Run("a target the inverse does not declare", func(t *testing.T) {
		m := &Roll{schema: "public", target: "app"}
		err := m.validateInverses(context.Background(), []*migrations.Migration{inverse()}, false)
		require.ErrorIs(t, err, ErrTargetRequired)
	})
}
