// SPDX-License-Identifier: Apache-2.0

package roll

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/schema"
	"github.com/xataio/pgroll/pkg/state"
)

// SealedRevertPlan describes a revert of SEALED history: the forward
// migrations to be undone (newest first), the boundary the database returns
// to, and the synthesized inverse train.
//
// Unlike a window revert, a sealed revert is best-effort for data: the
// forward migrations' contraction has physically run, so dropped values are
// re-derived through the original up/down expressions rather than restored.
// Schema shape is restored exactly (modulo snapshot fidelity).
type SealedRevertPlan struct {
	// Targets are the sealed migrations to undo, newest first.
	Targets []string
	// Boundary is the migration that becomes the history leaf.
	Boundary string
	// BoundaryVersionSchema is its version schema name (the schema apps
	// must be repinned to).
	BoundaryVersionSchema string
	// Inverses is the synthesized inverse train, in application order.
	Inverses []*migrations.Migration
}

// pollutionMarkers identify pgroll-internal expand artifacts inside a
// stored resulting_schema; their presence means the snapshot was captured
// mid-flight and cannot anchor inverse synthesis.
var pollutionMarkers = []string{"_pgroll_new_", "_pgroll_needs_backfill", "_pgroll_del_", "_pgroll_dup_"}

// sealedRevertOptions holds options for RevertSealed.
type sealedRevertOptions struct {
	expandOnly bool
}

// SealedRevertOption is a functional option for RevertSealed.
type SealedRevertOption func(*sealedRevertOptions)

// WithExpandOnly makes RevertSealed stop after the inverse train's expand
// phase: the final inverse migration is left active (its version schema — the
// restored boundary projection — exists alongside the current one), and
// nothing is contracted or pruned. This is the zero-downtime revert split:
// apps repin to the restored schema between this call and the `pgroll
// complete` that contracts the inverses and prunes history.
func WithExpandOnly() SealedRevertOption {
	return func(o *sealedRevertOptions) { o.expandOnly = true }
}

// PlanRevertSealed computes the plan for reverting sealed history down to
// (but not including) the named boundary migration.
func (m *Roll) PlanRevertSealed(ctx context.Context, to string) (*SealedRevertPlan, error) {
	if _, err := m.state.GetActiveMigration(ctx, m.schema); err == nil {
		return nil, fmt.Errorf("a migration is in progress; complete or roll it back before reverting sealed history")
	}

	unsealed, err := m.state.UnsealedMigrations(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	if len(unsealed) > 0 {
		return nil, fmt.Errorf("the revert window is open (%d unsealed migration(s)); revert it first with a plain revert", len(unsealed))
	}

	return m.planSealedSegment(ctx, to, "", nil)
}

// PlanRevertSealedBelowWindow plans the sealed leg of a composed revert while
// the revert window is still open: the segment spans (to, through], where
// `through` is the window's lower boundary — the newest SEALED row the leg
// will revert. Used to preview and validate the sealed leg before the window
// leg executes; the actual execution re-plans via RevertSealed once the
// window has been walked back.
func (m *Roll) PlanRevertSealedBelowWindow(ctx context.Context, to, through string) (*SealedRevertPlan, error) {
	if through == "" {
		return nil, fmt.Errorf("the sealed leg of a composed revert needs the window's lower boundary")
	}
	return m.planSealedSegment(ctx, to, through, nil)
}

// planResumedRevert plans the revert a re-run of an interrupted one carries
// out once it has undone the inverses already started: the segment ends at the
// newest migration that is not one of them, and the train starts from the
// schema recorded when that migration was contracted.
func (m *Roll) planResumedRevert(ctx context.Context, to string) (*SealedRevertPlan, error) {
	history, err := m.state.SchemaHistoryWithInferred(ctx, m.schema)
	if err != nil {
		return nil, fmt.Errorf("unable to read schema history: %w", err)
	}
	through := ""
	for _, h := range history {
		if h.Migration.RevertOf == "" {
			through = h.Migration.Name
		}
	}
	start, err := m.state.SchemaAfterMigration(ctx, m.schema, through)
	if err != nil {
		return nil, fmt.Errorf("unable to read the snapshot of %q: %w", through, err)
	}
	return m.planSealedSegment(ctx, to, through, start)
}

// planSealedSegment computes the inverse plan for the sealed history segment
// (to, through]; an empty `through` means the segment extends to the history
// leaf. start is the schema the inverse train will start from; nil when that
// is the schema as it is now, or, with a `through`, not known yet.
func (m *Roll) planSealedSegment(ctx context.Context, to, through string, start *schema.Schema) (*SealedRevertPlan, error) {
	// Inferred rows are included here, unlike everywhere else: out-of-band DDL
	// inside the segment is a real schema change that inversion cannot honestly
	// undo, and the refusal below can only fire on a row it can see.
	history, err := m.state.SchemaHistoryWithInferred(ctx, m.schema)
	if err != nil {
		return nil, fmt.Errorf("unable to read schema history: %w", err)
	}

	floor, err := m.state.BaselineFloor(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	to, err = m.revertBoundary(ctx, to)
	if err != nil {
		return nil, err
	}

	// Locate the boundary: a row the baseline does not fold in, or the floor
	// beneath them all (revert everything since).
	boundaryIdx := -1
	for i, h := range history {
		if h.Migration.Name == to {
			boundaryIdx = i
			break
		}
	}

	// Only rows applied after the floor can be reverted. A row applied
	// before it has folded migrations above it whose files are gone: they
	// cannot be inverted, and the row's snapshot is not the schema beneath
	// whatever came after them.
	var segment []state.HistoryEntry
	switch {
	case boundaryIdx >= 0:
		if floor != nil && !history[boundaryIdx].CreatedAt.After(floor.CreatedAt) {
			return nil, fmt.Errorf(
				"history above %q is not contiguous: %q was applied after it and is folded into "+
					"the baseline, so it cannot be reverted; the oldest state a revert can restore "+
					"is the one after %q", to, floor.Name, floor.Name,
			)
		}
		segment = history[boundaryIdx+1:]
	case floor != nil && floor.Name == to:
		for i, h := range history {
			if h.CreatedAt.After(floor.CreatedAt) {
				segment = history[i:]
				break
			}
		}
	default:
		return nil, fmt.Errorf("migration %q not found in history", to)
	}

	if through != "" {
		// The window's lower boundary is the boundary itself: nothing
		// sealed lies between them.
		if through == to {
			return nil, nil
		}
		throughIdx := -1
		for i, h := range segment {
			if h.Migration.Name == through {
				throughIdx = i
				break
			}
		}
		if throughIdx == -1 {
			return nil, fmt.Errorf("migration %q is not above the boundary %q", through, to)
		}
		segment = segment[:throughIdx+1]
	}
	if len(segment) == 0 {
		return nil, nil // already at the boundary
	}

	// Parse the forward migrations and refuse the shapes inversion cannot
	// honestly cover.
	forward := make([]*migrations.Migration, 0, len(segment))
	targets := make([]string, 0, len(segment))
	for _, h := range segment {
		raw := h.Migration
		mig, err := migrations.ParseMigration(&raw)
		if err != nil {
			return nil, fmt.Errorf("unable to parse migration %q: %w", raw.Name, err)
		}
		if mig.Irreversible {
			return nil, fmt.Errorf("migration %q is marked irreversible and cannot be inverted", mig.Name)
		}
		if len(mig.Operations) == 0 {
			return nil, fmt.Errorf("migration %q has no operations (inferred or stamped DDL?) and cannot be inverted", mig.Name)
		}
		forward = append(forward, mig)
		targets = append(targets, mig.Name)
	}

	// The boundary snapshot anchors all inverse synthesis; it must be a
	// clean post-contraction state, not a mid-flight capture.
	boundarySchema, err := m.state.SchemaAfterMigration(ctx, m.schema, to)
	if err != nil {
		return nil, fmt.Errorf("unable to read boundary snapshot for %q: %w", to, err)
	}
	rawSnapshot, err := json.Marshal(boundarySchema)
	if err != nil {
		return nil, err
	}
	for _, marker := range pollutionMarkers {
		if strings.Contains(string(rawSnapshot), marker) {
			return nil, fmt.Errorf(
				"migration %q is not a clean train boundary (its snapshot contains in-flight pgroll artifacts); "+
					"choose a deployment-final migration", to,
			)
		}
	}

	inverses, err := migrations.InvertSegment(ctx, forward, boundarySchema)
	if err != nil {
		return nil, err
	}

	boundaryMig, err := m.state.GetMigration(ctx, m.schema, to)
	if err != nil {
		return nil, err
	}

	// The last inverse projects the schema the revert restores. The others
	// are recorded in history but project nothing.
	for _, inv := range inverses {
		inv.VersionSchema = migrations.InverseVersionSchema(m.schema, inv.Name)
	}
	inverses[len(inverses)-1].VersionSchema = boundaryMig.VersionSchemaName()

	if start == nil && through == "" && !m.skipValidation {
		start, err = m.state.ReadSchema(ctx, m.schema)
		if err != nil {
			return nil, fmt.Errorf("unable to read schema: %w", err)
		}
	}
	if err := m.validateInverses(ctx, inverses, start); err != nil {
		return nil, err
	}

	// Reverse targets to newest-first for display symmetry with RevertPlan.
	for i, j := 0, len(targets)-1; i < j; i, j = i+1, j-1 {
		targets[i], targets[j] = targets[j], targets[i]
	}

	return &SealedRevertPlan{
		Targets:               targets,
		Boundary:              to,
		BoundaryVersionSchema: boundaryMig.VersionSchemaName(),
		Inverses:              inverses,
	}, nil
}

// validateInverses refuses an inverse train holding a migration that Start
// would refuse, before any of it runs: a train that stops part-way leaves the
// database between two deployments.
//
// start is the schema the train starts from. For a leg planned beneath an open
// revert window it is nil, so only what needs no schema is checked;
// RevertSealed plans again once the window is walked back.
func (m *Roll) validateInverses(ctx context.Context, inverses []*migrations.Migration, start *schema.Schema) error {
	for _, inv := range inverses {
		if err := m.validateTarget(inv); err != nil {
			return migrations.InverseNotStartableError{Name: inv.RevertOf, Err: err}
		}
		if m.skipValidation {
			continue
		}
		if err := m.validateStatic(inv); err != nil {
			return migrations.InverseNotStartableError{Name: inv.RevertOf, Err: err}
		}
	}
	if m.skipValidation || start == nil {
		return nil
	}
	return migrations.ValidateInverseTrain(ctx, inverses, start)
}

// interruptedRevert is a sealed revert that left inverse migrations in
// history.
type interruptedRevert struct {
	// boundary is the migration its inverses, once pruned, restore.
	boundary string
	// unsealed is the number of inverses still in their expand phase.
	unsealed int
	// contracting: its contraction began and did not finish. The version
	// schema it reverts is gone, and inverses that already contracted cannot
	// be undone, so finishing the contraction is the only way on.
	contracting bool
}

// interruptedRevert returns the state an unfinished sealed revert left, or nil
// when there is none.
func (m *Roll) interruptedRevert(ctx context.Context) (*interruptedRevert, error) {
	latest, err := m.state.LatestMigration(ctx, m.schema)
	if err != nil || latest == nil {
		return nil, err
	}
	leaf, err := m.state.GetMigration(ctx, m.schema, *latest)
	if err != nil {
		return nil, err
	}
	if leaf.RevertOf == "" {
		return nil, nil
	}

	unsealed, err := m.state.UnsealedMigrations(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	for _, r := range unsealed {
		if r.Migration.RevertOf == "" {
			return nil, nil
		}
	}
	deferred, err := m.state.DeferredCompletes(ctx, m.schema)
	if err != nil {
		return nil, fmt.Errorf("unable to query deferred completes: %w", err)
	}
	boundary, inverses, err := m.pendingRevertBoundary(ctx)
	if err != nil {
		return nil, err
	}

	// Contraction seals the inverses it is about to contract, so a sealed one
	// beside work still to do means it began.
	return &interruptedRevert{
		boundary:    boundary,
		unsealed:    len(unsealed),
		contracting: len(unsealed) < inverses && len(unsealed)+len(deferred) > 0,
	}, nil
}

// finishContracting finishes the contraction an interrupted revert began.
func (m *Roll) finishContracting(ctx context.Context) error {
	active, err := m.state.IsActiveMigrationPeriod(ctx, m.schema)
	if err != nil {
		return err
	}
	if active {
		return m.Complete(ctx)
	}
	_, _, err = m.FinishContraction(ctx)
	return err
}

// PendingSealedRevertResume reports whether the database is in one of the
// intermediate states an interrupted sealed revert leaves behind, returning
// a short operator-facing description of what a re-run will do, or "" when
// there is nothing to resume. The CLI checks this BEFORE planning a fresh
// revert: PlanRevertSealed refuses exactly these states (open window, active
// migration), so without the check the in-engine resume in RevertSealed
// would be unreachable from the command line.
func (m *Roll) PendingSealedRevertResume(ctx context.Context) (string, error) {
	pending, err := m.interruptedRevert(ctx)
	if err != nil || pending == nil {
		return "", err
	}
	return pending.String(), nil
}

func (r *interruptedRevert) String() string {
	switch {
	case r.contracting:
		return fmt.Sprintf(
			"a sealed revert to %q stopped while contracting; its inverse migrations can no longer be "+
				"undone, only finished", r.boundary,
		)
	case r.unsealed > 0:
		return fmt.Sprintf(
			"an interrupted sealed revert left %d partially-applied inverse migration(s); "+
				"they will be rolled back losslessly and the revert re-run from the start",
			r.unsealed,
		)
	default:
		return fmt.Sprintf(
			"a previous sealed revert to %q applied its inverse migrations but was "+
				"interrupted before pruning history; the prune will be completed", r.boundary,
		)
	}
}

// RevertSealed executes a sealed-history revert: the synthesized inverse
// train runs forward through the normal expand/contract engine (so the
// revert is itself zero-downtime), is completed and drained, and then both
// the forward migrations and their inverses are pruned from history,
// leaving the boundary as the leaf — exactly as if the segment had never
// been applied. Schema-exact; data best-effort.
//
// Under WithExpandOnly the run stops after the final inverse's Start: the
// restored boundary projection exists alongside the current schema, apps
// repin to it, and a subsequent `pgroll complete` contracts the inverses and
// finishes the prune (see FinishPendingSealedRevert).
//
// Crash recovery, by re-running with the same options:
//   - interrupted while the inverse train was applying: the partial inverse
//     rows are unsealed (still in their expand phase), so they are walked
//     back out with the standard window revert and the run restarts cleanly;
//   - interrupted while contracting: inverses that already contracted cannot
//     be undone, so the contraction is finished. WithExpandOnly refuses, since
//     nothing is left to expand, and names the command that finishes it;
//   - interrupted after the final inverse completed but before the prune:
//     the leaf is a sealed inverse row, and the prune is finished.
//
// The last two finish the revert that was interrupted, so they refuse a `to`
// other than its own.
func (m *Roll) RevertSealed(ctx context.Context, to string, cfg *backfill.Config, opts ...SealedRevertOption) (*SealedRevertPlan, error) {
	var o sealedRevertOptions
	for _, opt := range opts {
		opt(&o)
	}
	to, err := m.revertBoundary(ctx, to)
	if err != nil {
		return nil, err
	}
	pending, err := m.interruptedRevert(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case pending == nil:
	case pending.unsealed > 0 && !pending.contracting:
		m.logger.Info("undoing a partially-applied inverse train from an interrupted sealed revert", "count", pending.unsealed)
		if _, err := m.Revert(ctx); err != nil {
			return nil, fmt.Errorf("unable to undo the partial inverse train: %w", err)
		}
	default:
		if err := pending.refuse(to, o.expandOnly); err != nil {
			return nil, err
		}
		if pending.contracting {
			m.logger.Info("finishing the contraction of an interrupted sealed revert", "boundary", to)
			if err := m.finishContracting(ctx); err != nil {
				return nil, fmt.Errorf("unable to finish contracting the revert to %q; fix the cause and run "+
					"`pgroll complete`: %w", to, err)
			}
		}
		return m.finishSealedRevert(ctx, to)
	}

	plan, err := m.PlanRevertSealed(ctx, to)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, nil
	}

	if cfg == nil {
		cfg = backfill.NewConfig()
	}

	// Apply the inverse train the way `pgroll migrate --complete` applies a
	// forward one — except the final Complete is NOT deferred: a revert is
	// not a deployment to keep revertible, it must finish (drain its own
	// deferred queue) so the prune below leaves no queued work behind.
	//
	// The revisions pin the current schema or the restored one, which the
	// last inverse projects, so the inverse train's triggers key on that.
	target := WithTrainTarget(plan.Inverses[len(plan.Inverses)-1])
	for i, inv := range plan.Inverses {
		final := i == len(plan.Inverses)-1
		if final {
			if err := m.Start(ctx, inv, cfg, target); err != nil {
				return nil, fmt.Errorf("unable to start inverse migration %q: %w", inv.Name, err)
			}
			if o.expandOnly {
				m.logger.Info("expand-only revert: final inverse left active; repin apps to the "+
					"restored schema, then run `pgroll complete` to contract and finish the revert",
					"inverse", inv.Name,
					"schema", VersionedSchemaName(m.schema, plan.BoundaryVersionSchema))
				return plan, nil
			}
			if err := m.Complete(ctx); err != nil {
				return nil, fmt.Errorf("unable to complete inverse migration %q: %w", inv.Name, err)
			}
			continue
		}
		if err := m.Start(ctx, inv, cfg, WithoutVersionSchema(), target); err != nil {
			return nil, fmt.Errorf("unable to start inverse migration %q: %w", inv.Name, err)
		}
		completeOpt := WithSkipSchemaDrop()
		if inv.CompleteMustBeDeferred() {
			completeOpt = WithDeferComplete()
		}
		if err := m.Complete(ctx, completeOpt); err != nil {
			return nil, fmt.Errorf("unable to complete inverse migration %q: %w", inv.Name, err)
		}
	}

	if err := m.pruneSealedRevert(ctx, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// refuse returns why re-running a revert, bounded by `to`, cannot finish one
// that got as far as contracting, or nil when it can.
func (r *interruptedRevert) refuse(to string, expandOnly bool) error {
	if to != r.boundary {
		return fmt.Errorf("a revert to %q is unfinished and past undoing; run `pgroll complete` to finish it, "+
			"then revert to %q", r.boundary, to)
	}
	if r.contracting && expandOnly {
		return fmt.Errorf("the revert to %q has started contracting, so there is nothing left to expand; "+
			"run `pgroll complete` to finish it", r.boundary)
	}
	return nil
}

// FinishPendingSealedRevert finishes a sealed revert whose inverse train has
// fully applied but was never pruned — the history leaf is a sealed inverse
// (RevertOf) row. This is the second half of a split (`revert --expand-only`)
// revert, and the resume path for a revert interrupted between its final
// Complete and its prune. The boundary is derived from history: the newest
// row that is neither an inverse nor a target of the inverses above it (or
// the baseline when the whole post-baseline history is being unwound).
// Returns the finished plan, or nil when the leaf is not an inverse row.
func (m *Roll) FinishPendingSealedRevert(ctx context.Context) (*SealedRevertPlan, error) {
	latest, err := m.state.LatestMigration(ctx, m.schema)
	if err != nil || latest == nil {
		return nil, err
	}
	leaf, err := m.state.GetMigration(ctx, m.schema, *latest)
	if err != nil {
		return nil, err
	}
	if leaf.RevertOf == "" {
		return nil, nil
	}
	boundary, _, err := m.pendingRevertBoundary(ctx)
	if err != nil {
		return nil, err
	}
	return m.finishSealedRevert(ctx, boundary)
}

// pendingRevertBoundary returns the migration beneath an unpruned inverse
// train and the migrations it reverts (see FinishPendingSealedRevert), and the
// number of inverses in the train.
func (m *Roll) pendingRevertBoundary(ctx context.Context) (string, int, error) {
	history, err := m.state.SchemaHistoryWithInferred(ctx, m.schema)
	if err != nil {
		return "", 0, err
	}
	floor, err := m.state.BaselineFloor(ctx, m.schema)
	if err != nil {
		return "", 0, err
	}
	reverted := make(map[string]bool)
	boundary := ""
	for i := len(history) - 1; i >= 0; i-- {
		// A row applied before the floor is beneath anything a revert
		// could have undone: the boundary is the floor.
		if floor != nil && !history[i].CreatedAt.After(floor.CreatedAt) {
			break
		}
		raw := history[i].Migration
		if raw.RevertOf != "" {
			reverted[raw.RevertOf] = true
			continue
		}
		if reverted[raw.Name] {
			continue
		}
		boundary = raw.Name
		break
	}
	if boundary == "" {
		if floor == nil {
			return "", 0, fmt.Errorf("cannot finish the pending revert: no boundary found beneath the inverse train")
		}
		boundary = floor.Name
	}
	return boundary, len(reverted), nil
}

// finishSealedRevert completes an interrupted run whose inverse train fully
// applied but was never pruned: the history leaf is a sealed inverse row.
// Returns the reconstructed plan when it finished such a run, nil when
// there is nothing to resume.
func (m *Roll) finishSealedRevert(ctx context.Context, to string) (*SealedRevertPlan, error) {
	latest, err := m.state.LatestMigration(ctx, m.schema)
	if err != nil || latest == nil {
		return nil, err
	}
	leaf, err := m.state.GetMigration(ctx, m.schema, *latest)
	if err != nil {
		return nil, err
	}
	if leaf.RevertOf == "" {
		return nil, nil
	}

	history, err := m.state.SchemaHistoryWithInferred(ctx, m.schema)
	if err != nil {
		return nil, err
	}
	plan := &SealedRevertPlan{Boundary: to}
	for i := len(history) - 1; i >= 0; i-- {
		raw := history[i].Migration
		if raw.Name == to {
			break
		}
		mig, err := migrations.ParseMigration(&raw)
		if err != nil {
			return nil, fmt.Errorf("unable to parse migration %q: %w", raw.Name, err)
		}
		if mig.RevertOf != "" {
			plan.Inverses = append(plan.Inverses, mig)
			plan.Targets = append(plan.Targets, mig.RevertOf)
		}
	}
	if len(plan.Inverses) == 0 {
		return nil, nil
	}

	if boundaryMig, err := m.state.GetMigration(ctx, m.schema, to); err == nil {
		plan.BoundaryVersionSchema = boundaryMig.VersionSchemaName()
	}

	m.logger.Info("finishing an interrupted sealed revert", "inverses", len(plan.Inverses))
	if err := m.pruneSealedRevert(ctx, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// pruneSealedRevert removes the forward migrations and their inverses from
// history in one transaction, leaving the boundary as the leaf, and ensures
// its version schema exists. Before pruning it records re-application
// tombstones for the forward migrations: pruning makes their unchanged
// files look unapplied again, and without a tombstone the next convergent
// deploy would silently re-run the DDL this revert just undid. Recording
// before the prune is crash-safe — a tombstone for a still-applied
// migration is inert.
func (m *Roll) pruneSealedRevert(ctx context.Context, plan *SealedRevertPlan) error {
	tombstones := make([]state.Tombstone, 0, len(plan.Targets))
	for _, name := range plan.Targets {
		mig, err := m.state.GetMigration(ctx, m.schema, name)
		if err != nil {
			return fmt.Errorf("unable to load reverted migration %q for its tombstone: %w", name, err)
		}
		hash, err := mig.ContentHash()
		if err != nil {
			return err
		}
		tombstones = append(tombstones, state.Tombstone{Name: name, ContentHash: hash})
	}
	if err := m.state.RecordRevertedMigrations(ctx, m.schema, tombstones); err != nil {
		return err
	}

	names := make([]string, 0, 2*len(plan.Inverses))
	names = append(names, plan.Targets...)
	for _, inv := range plan.Inverses {
		names = append(names, inv.Name)
	}
	if err := m.state.Prune(ctx, m.schema, names); err != nil {
		return fmt.Errorf("unable to prune reverted history: %w", err)
	}
	if err := m.ensureLeafVersionSchema(ctx); err != nil {
		return fmt.Errorf("unable to materialize the boundary's version schema: %w", err)
	}
	return nil
}
