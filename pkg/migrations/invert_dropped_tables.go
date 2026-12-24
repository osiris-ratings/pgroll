// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"regexp"
	"slices"

	pgq "github.com/xataio/pg_query_go/v6"
)

// inverseStep is one operation of an inverse train.
type inverseStep struct {
	mig  *Migration
	op   Operation
	moot bool // left out of the train, see dropMootSQL
}

// settleDroppedTables adjusts an inverse train to the tables it drops, which
// are the ones the reverted migrations created.
//
// Each drop_table leaves its table's name alone until the train completes.
// Renaming the table at Start, as a drop_table does by default, would take it
// from under the inverses before it: their queued Completes and raw SQL, and
// the triggers that write their columns for apps still on the reverted
// version, all use its name.
//
// The rename stays where a later inverse recreates a table under that name. A
// train that also has an inverse of the first kind there is refused.
func settleDroppedTables(schemaName string, train []*Migration) error {
	var steps []*inverseStep
	for _, mig := range train {
		for _, op := range mig.Operations {
			steps = append(steps, &inverseStep{mig: mig, op: op})
		}
	}

	for i, s := range steps {
		drop, ok := s.op.(*OpDropTable)
		if !ok {
			continue
		}
		names, before := tableUsesBefore(steps[:i], drop.Name)
		dropMootSQL(schemaName, names, before)

		replaced := slices.IndexFunc(steps[i+1:], func(s *inverseStep) bool {
			create, ok := s.op.(*OpCreateTable)
			return ok && slices.Contains(names, create.Name)
		})
		if replaced == -1 {
			drop.OnComplete = true
			continue
		}
		for _, earlier := range before {
			if !earlier.moot && earlier.mig.CompleteMustBeDeferred() && refersToTable(earlier.op, names) {
				return InverseOnReplacedTableError{
					Name:       earlier.mig.RevertOf,
					Table:      drop.Name,
					ReplacedBy: steps[i+1+replaced].mig.RevertOf,
				}
			}
		}
	}

	for _, mig := range train {
		mig.Operations = slices.DeleteFunc(mig.Operations, func(op Operation) bool {
			return slices.ContainsFunc(steps, func(s *inverseStep) bool { return s.moot && s.op == op })
		})
	}
	return nil
}

// tableUsesBefore walks back from the drop of a table to the start of the
// train, or to the step that created the table. It returns the names the table
// goes by there (a rename changes the physical one only at Complete) and the
// steps walked.
func tableUsesBefore(steps []*inverseStep, name string) ([]string, []*inverseStep) {
	names := []string{name}
	for i := len(steps) - 1; i >= 0; i-- {
		switch op := steps[i].op.(type) {
		case *OpRenameTable:
			if op.To == name {
				name = op.From
				names = append(names, name)
			}
		case *OpCreateTable:
			if op.Name == name {
				return names, steps[i+1:] // before this the name was another table's
			}
		}
	}
	return names, steps
}

// dropMootSQL marks the raw SQL that only changes constraints or column
// defaults of a table the train goes on to drop. Its effects go with the
// table, but it can fail first: putting back a narrower CHECK fails on a row
// the reverted version was right to write.
//
// SQL is moot only while nothing between it and the drop could rely on it, so
// the walk from the drop stops at the first step that might.
func dropMootSQL(schemaName string, names []string, before []*inverseStep) {
	for _, s := range slices.Backward(before) {
		switch op := s.op.(type) {
		case *OpRawSQL:
			if !changesOnlyTable(op.Up, schemaName, names) {
				return
			}
			s.moot = true
		case *OpDropColumn, *OpRenameTable:
		default:
			if refersToTable(op, names) {
				return
			}
		}
	}
}

// changesOnlyTable reports whether every statement is an ALTER TABLE of one
// of the names that touches nothing but its constraints, nullability and
// defaults. SQL that does not parse is not.
func changesOnlyTable(sql, schemaName string, names []string) bool {
	tree, err := pgq.Parse(sql)
	if err != nil || len(tree.GetStmts()) == 0 {
		return false
	}
	for _, stmt := range tree.GetStmts() {
		alter := stmt.GetStmt().GetAlterTableStmt()
		if alter == nil || alter.GetObjtype() != pgq.ObjectType_OBJECT_TABLE {
			return false
		}
		relation := alter.GetRelation()
		if in := relation.GetSchemaname(); in != "" && in != schemaName {
			return false
		}
		if !slices.Contains(names, relation.GetRelname()) {
			return false
		}
		for _, node := range alter.GetCmds() {
			cmd := node.GetAlterTableCmd()
			switch cmd.GetSubtype() {
			case pgq.AlterTableType_AT_AddConstraint,
				pgq.AlterTableType_AT_DropConstraint,
				pgq.AlterTableType_AT_ValidateConstraint,
				pgq.AlterTableType_AT_SetNotNull,
				pgq.AlterTableType_AT_DropNotNull,
				pgq.AlterTableType_AT_ColumnDefault:
			default:
				return false
			}
			if cmd.GetBehavior() == pgq.DropBehavior_DROP_CASCADE {
				return false
			}
		}
	}
	return true
}

// refersToTable reports whether the operation uses one of the names for a
// table that already exists. Raw SQL is searched for the name as a whole word.
func refersToTable(op Operation, names []string) bool {
	table := ""
	switch o := op.(type) {
	case *OpRawSQL:
		return slices.ContainsFunc(names, func(name string) bool {
			return regexp.MustCompile(`(?i)(^|[^\w$])` + regexp.QuoteMeta(name) + `($|[^\w$])`).MatchString(o.Up)
		})
	case *OpRenameTable:
		table = o.From
	case *OpAddColumn:
		table = o.Table
	case *OpDropColumn:
		table = o.Table
	case *OpAlterColumn:
		table = o.Table
	case *OpRenameColumn:
		table = o.Table
	case *OpRenameConstraint:
		table = o.Table
	case *OpCreateConstraint:
		table = o.Table
	case *OpDropConstraint:
		table = o.Table
	case *OpDropMultiColumnConstraint:
		table = o.Table
	}
	return slices.Contains(names, table)
}
