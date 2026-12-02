package edit

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Moderation tools. Each produces ordinary new revisions (nothing is
// rewritten), logged under the moderator's changeset, so a revert can
// itself be reverted.

func currentRev(ctx context.Context, tx pgx.Tx, id uuid.UUID) (int, error) {
	var rev int
	err := tx.QueryRow(ctx, "SELECT rev FROM core.place WHERE id = $1", id).Scan(&rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, reject("place %s not found", id)
	}
	return rev, err
}

func set(ctx context.Context, tx pgx.Tx, user User, changesetID int64, id uuid.UUID,
	want map[string]*string, revertsRev *int, now time.Time) (Result, error) {
	rev, err := currentRev(ctx, tx, id)
	if err != nil {
		var rej rejectError
		if errors.As(err, &rej) {
			return Result{Status: "rejected", PlaceID: &id, Error: rej.msg}, nil
		}
		return Result{}, err
	}
	return Apply(ctx, tx, user, changesetID, Edit{
		EditID: uuid.New(), Op: opSet, PlaceID: &id, BaseRev: rev, MadeAt: now,
		want: want, revertsRev: revertsRev,
	}, now)
}

// RevertPlace makes a place look exactly as it did at revision toRev.
func RevertPlace(ctx context.Context, tx pgx.Tx, user User, changesetID int64, id uuid.UUID, toRev int, now time.Time) (Result, error) {
	rev, err := currentRev(ctx, tx, id)
	if err != nil {
		return Result{}, err
	}
	if toRev < 1 || toRev >= rev {
		return Result{}, reject("to_rev must be between 1 and %d", rev-1)
	}
	target, err := loadRevision(ctx, tx, id, toRev)
	if err != nil {
		return Result{}, err
	}
	cur, err := loadRevision(ctx, tx, id, rev)
	if err != nil {
		return Result{}, err
	}
	want := map[string]*string{}
	for k := range cur {
		if _, ok := target[k]; !ok {
			want[k] = nil
		}
	}
	for k, v := range target {
		want[k] = &v
	}
	return set(ctx, tx, user, changesetID, id, want, &toRev, now)
}

// RevertChangeset undoes what one changeset did. Per place, every field the
// changeset changed goes back to its value before the changeset, unless
// someone else changed that field afterwards (their work is kept). Places
// the changeset created are deleted.
func RevertChangeset(ctx context.Context, tx pgx.Tx, user User, changesetID, target int64, now time.Time) ([]Result, error) {
	rows, err := tx.Query(ctx, `SELECT place_id, min(rev), max(rev) FROM core.place_revision
		WHERE changeset_id = $1 GROUP BY place_id ORDER BY min(seq)`, target)
	if err != nil {
		return nil, err
	}
	type touched struct {
		ID       uuid.UUID
		Min, Max int
	}
	places, err := pgx.CollectRows(rows, pgx.RowToStructByPos[touched])
	if err != nil {
		return nil, err
	}

	var results []Result
	for _, p := range places {
		if p.Min == 1 {
			deleted := `"deleted"`
			res, err := set(ctx, tx, user, changesetID, p.ID, map[string]*string{"status": &deleted}, nil, now)
			if err != nil {
				return nil, err
			}
			results = append(results, res)
			continue
		}
		var byTarget, byOthers []string
		if err := tx.QueryRow(ctx, `SELECT
			coalesce(array_agg(DISTINCT f) FILTER (WHERE changeset_id = $2), '{}'),
			coalesce(array_agg(DISTINCT f) FILTER (WHERE changeset_id <> $2 AND rev > $3), '{}')
			FROM core.place_revision, unnest(changed) AS f WHERE place_id = $1`,
			p.ID, target, p.Min).Scan(&byTarget, &byOthers); err != nil {
			return nil, err
		}
		before, err := loadRevision(ctx, tx, p.ID, p.Min-1)
		if err != nil {
			return nil, err
		}
		want := map[string]*string{}
		for _, f := range byTarget {
			if slices.Contains(byOthers, f) {
				continue
			}
			if v, ok := before[f]; ok {
				want[f] = &v
			} else {
				want[f] = nil
			}
		}
		if len(want) == 0 {
			id := p.ID
			results = append(results, Result{Status: "unchanged", PlaceID: &id})
			continue
		}
		reverts := p.Min - 1
		res, err := set(ctx, tx, user, changesetID, p.ID, want, &reverts, now)
		if err != nil {
			return nil, err
		}
		results = append(results, res)
	}
	return results, nil
}

// SetField sets one field to a value (nil removes it). Used to resolve a
// conflict in favour of the value that lost.
func SetField(ctx context.Context, tx pgx.Tx, user User, changesetID int64, id uuid.UUID, field string, value *string, now time.Time) (Result, error) {
	return set(ctx, tx, user, changesetID, id, map[string]*string{field: value}, nil, now)
}

// DeletePlace deletes a place as a moderator, e.g. on a removal request.
// Like any delete it is a new revision, so it can be restored.
func DeletePlace(ctx context.Context, tx pgx.Tx, user User, changesetID int64, id uuid.UUID, now time.Time) (Result, error) {
	deleted := `"deleted"`
	return set(ctx, tx, user, changesetID, id, map[string]*string{"status": &deleted}, nil, now)
}
