// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xataio/pgroll/pkg/schema"
)

func TestInvertSegmentDropsMootSQL(t *testing.T) {
	t.Parallel()

	raw := func(name, down string) *Migration {
		return &Migration{Name: name, Operations: Operations{&OpRawSQL{Up: "SELECT 1", Down: down}}}
	}
	create := func(table string) *Migration {
		return &Migration{Name: "01_create", Operations: Operations{&OpCreateTable{
			Name: table, Columns: []Column{{Name: "id", Type: "integer", Pk: true}},
		}}}
	}
	addNote := &Migration{Name: "02_add", Operations: Operations{&OpAddColumn{
		Table: "items", Column: Column{Name: "note", Type: "text", Nullable: true},
	}}}
	const check = `ALTER TABLE public.items DROP CONSTRAINT IF EXISTS c, ADD CONSTRAINT c CHECK (id > 0)`

	for name, tc := range map[string]struct {
		segment []*Migration
		runs    bool // whether the inverse of the last migration still runs its SQL
	}{
		"constraint of a table the train drops": {[]*Migration{create("items"), addNote, raw("03_raw", check)}, false},
		"several statements":                    {[]*Migration{create("items"), raw("03_raw", check+`; ALTER TABLE items ALTER id SET NOT NULL`)}, false},
		"table under an earlier name": {[]*Migration{
			create("items"), raw("02_raw", check),
			{Name: "03_rename", Operations: Operations{&OpRenameTable{From: "items", To: "things"}}},
			raw("04_raw", `ALTER TABLE things DROP CONSTRAINT c`),
		}, false},
		"table the train keeps":       {[]*Migration{create("others"), raw("03_raw", check)}, true},
		"table of another schema":     {[]*Migration{create("items"), raw("03_raw", `ALTER TABLE etl.items DROP CONSTRAINT c`)}, true},
		"another statement beside it": {[]*Migration{create("items"), raw("03_raw", check+`; DELETE FROM others`)}, true},
		"dropped with its dependents": {[]*Migration{create("items"), raw("03_raw", `ALTER TABLE items DROP CONSTRAINT c CASCADE`)}, true},
		"change to a column":          {[]*Migration{create("items"), raw("03_raw", `ALTER TABLE items DROP COLUMN x`)}, true},
		"SQL after it that may rely on it": {
			[]*Migration{create("items"), raw("02_raw", `DROP FUNCTION f`), raw("03_raw", check)}, true,
		},
		"SQL that does not parse": {[]*Migration{create("items"), raw("03_raw", `ALTER TABLE items DROP`)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			base := schema.New()
			base.Name = "public"
			inverses, err := InvertSegment(context.Background(), tc.segment, base)
			require.NoError(t, err)
			require.Len(t, inverses, len(tc.segment), "a migration left without operations still has its inverse")
			want := 0
			if tc.runs {
				want = 1
			}
			assert.Len(t, inverses[0].Operations, want)
			table := tc.segment[0].Operations[0].(*OpCreateTable).Name //nolint:forcetypeassert // create() made it
			assert.Equal(t, Operations{&OpDropTable{Name: table, OnComplete: true}}, inverses[len(inverses)-1].Operations)
		})
	}
}
