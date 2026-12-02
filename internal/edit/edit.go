// Package edit applies edits to places: validation, permissions, revision
// history and merging of concurrent (offline) edits.
//
// A place is handled as a flat set of fields: kind, name, geom, parent_id,
// osm, status and attrs.<key>. An edit says which revision it was based on
// and when it was made (client clock). For every field it changes:
//
//   - if nobody else changed that field since the base revision, it applies;
//   - otherwise the value with the newest made_at wins, and both values are
//     recorded in core.edit_conflict for a human to check.
package edit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Op string

const (
	OpCreate  Op = "create"
	OpModify  Op = "modify"
	OpDelete  Op = "delete"
	OpRestore Op = "restore"
)

// Edit is one change to one place, as sent by a client.
type Edit struct {
	EditID  uuid.UUID                  `json:"edit_id"`  // client-chosen, makes resending safe
	Op      Op                         `json:"op"`       // create, modify, delete, restore
	PlaceID *uuid.UUID                 `json:"place_id"` // required except for create (optional there)
	BaseRev int                        `json:"base_rev"` // revision the edit was made against (modify/delete/restore)
	MadeAt  time.Time                  `json:"made_at"`  // when the user made the edit
	Set     map[string]json.RawMessage `json:"set"`      // kind, name, geom, parent_id, osm, attrs

	// Set by moderation tools (Revert), never by clients.
	want       map[string]*string
	revertsRev *int
}

// opSet is the internal op behind Revert: set exact field values.
const opSet Op = "set"

// Result is the answer for one edit.
type Result struct {
	EditID    uuid.UUID  `json:"edit_id"`
	Status    string     `json:"status"` // applied, unchanged, rejected
	PlaceID   *uuid.UUID `json:"place_id,omitempty"`
	Rev       int        `json:"rev,omitempty"`
	Conflicts []Conflict `json:"conflicts,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// Conflict reports a field another edit had changed since base_rev.
type Conflict struct {
	Field string `json:"field"`
	Won   bool   `json:"won"` // true: this edit's value was kept
}

// User is the editing user.
type User struct {
	ID   uuid.UUID
	Role string
}

func (u User) atLeast(role string) bool {
	order := []string{"contributor", "trusted", "moderator", "admin"}
	return slices.Index(order, u.Role) >= slices.Index(order, role)
}

// rejectError is an edit the client got wrong or may not make; it becomes
// a "rejected" result, not a server error.
type rejectError struct{ msg string }

func (e rejectError) Error() string { return e.msg }

func reject(format string, args ...any) error { return rejectError{fmt.Sprintf(format, args...)} }

// fields maps a field name to its canonical JSON value. Absent = null.
type fields map[string]string

// Apply runs one edit inside tx and records it in core.edit_log. Rejected
// edits leave no change except the log entry. If the edit_id was seen
// before, the stored result is returned and nothing else happens.
func Apply(ctx context.Context, tx pgx.Tx, user User, changesetID int64, e Edit, now time.Time) (Result, error) {
	var stored []byte
	var owner uuid.UUID
	err := tx.QueryRow(ctx, "SELECT result, user_id FROM core.edit_log WHERE edit_id = $1", e.EditID).Scan(&stored, &owner)
	if err == nil {
		if owner != user.ID {
			return Result{EditID: e.EditID, Status: "rejected", Error: "edit_id already used"}, nil
		}
		var r Result
		return r, json.Unmarshal(stored, &r)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Result{}, err
	}

	if e.MadeAt.After(now) {
		e.MadeAt = now // a fast clock must not win every conflict
	}

	sp, err := tx.Begin(ctx) // savepoint: a rejected edit rolls back to here
	if err != nil {
		return Result{}, err
	}
	res, err := apply(ctx, sp, user, changesetID, e)
	var rej rejectError
	switch {
	case errors.As(err, &rej):
		if err := sp.Rollback(ctx); err != nil {
			return Result{}, err
		}
		res = Result{Status: "rejected", PlaceID: e.PlaceID, Error: rej.msg, Conflicts: res.Conflicts}
	case err != nil:
		sp.Rollback(ctx)
		return Result{}, err
	default:
		if err := sp.Commit(ctx); err != nil {
			return Result{}, err
		}
	}
	res.EditID = e.EditID

	body, _ := json.Marshal(res)
	_, err = tx.Exec(ctx, `INSERT INTO core.edit_log (edit_id, user_id, changeset_id, place_id, op, result)
		VALUES ($1, $2, $3, $4, $5, $6)`, e.EditID, user.ID, changesetID, res.PlaceID, string(e.Op), body)
	return res, err
}

func apply(ctx context.Context, tx pgx.Tx, user User, changesetID int64, e Edit) (Result, error) {
	if e.EditID == uuid.Nil {
		return Result{}, reject("edit_id is required")
	}
	if e.MadeAt.IsZero() {
		return Result{}, reject("made_at is required")
	}
	switch e.Op {
	case OpCreate:
		return create(ctx, tx, user, changesetID, e)
	case OpModify, OpDelete, OpRestore, opSet:
		if e.PlaceID == nil {
			return Result{}, reject("place_id is required for %s", e.Op)
		}
		return change(ctx, tx, user, changesetID, e)
	default:
		return Result{}, reject("op must be create, modify, delete or restore")
	}
}

func create(ctx context.Context, tx pgx.Tx, user User, changesetID int64, e Edit) (Result, error) {
	want, err := parseSet(e.Set)
	if err != nil {
		return Result{}, err
	}
	id := uuid.New()
	if e.PlaceID != nil {
		id = *e.PlaceID // client-chosen, so offline clients can refer to it (e.g. as parent)
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM core.place WHERE id = $1)", id).Scan(&exists); err != nil {
			return Result{}, err
		}
		if exists {
			return Result{}, reject("place %s already exists", id)
		}
	}
	next := fields{"status": `"active"`}
	madeAt := map[string]time.Time{"status": e.MadeAt}
	var changed []string
	for f, v := range want {
		if v != nil {
			next[f] = *v
			madeAt[f] = e.MadeAt
			changed = append(changed, f)
		}
	}
	if err := validate(ctx, tx, id, next, nil); err != nil {
		return Result{}, err
	}
	if err := write(ctx, tx, id, 1, next, madeAt, append(changed, "status"), user, changesetID, e.MadeAt, true, nil); err != nil {
		return Result{}, err
	}
	return Result{Status: "applied", PlaceID: &id, Rev: 1}, nil
}

func change(ctx context.Context, tx pgx.Tx, user User, changesetID int64, e Edit) (Result, error) {
	id := *e.PlaceID
	cur, rev, madeAt, createdBy, err := loadCurrent(ctx, tx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, reject("place %s not found", id)
	}
	if err != nil {
		return Result{}, err
	}
	if e.BaseRev < 1 || e.BaseRev > rev {
		return Result{}, reject("base_rev must be between 1 and the current rev %d", rev)
	}
	base, err := loadRevision(ctx, tx, id, e.BaseRev)
	if err != nil {
		return Result{}, err
	}

	var want map[string]*string
	switch e.Op {
	case OpModify:
		if want, err = parseSet(e.Set); err != nil {
			return Result{}, err
		}
		if len(want) == 0 {
			return Result{}, reject("set is empty")
		}
	case opSet:
		want = e.want
	case OpDelete, OpRestore:
		if len(e.Set) > 0 {
			return Result{}, reject("%s takes no set", e.Op)
		}
		if createdBy != user.ID && !user.atLeast("trusted") {
			return Result{}, reject("only the creator or a trusted user may %s this place", e.Op)
		}
		status := `"deleted"`
		if e.Op == OpRestore {
			status = `"active"`
		}
		want = map[string]*string{"status": &status}
	}

	// A modify made while the place still looked active, against a place
	// that has since been deleted: it competes with the delete like any
	// other field, and brings the place back if it is newer.
	if e.Op == OpModify && cur["status"] == `"deleted"` {
		if base["status"] == `"deleted"` {
			return Result{}, reject("place is deleted; restore it first")
		}
		active := `"active"`
		want["status"] = &active
	}

	next := fields{}
	for f, v := range cur {
		next[f] = v
	}
	var changed []string
	var conflicts []Conflict
	for _, f := range sortedKeys(want) {
		v := want[f]
		curV, curOK := cur[f]
		if equal(v, curV, curOK) {
			continue
		}
		baseV, baseOK := base[f]
		concurrent := !(baseOK == curOK && baseV == curV)
		won := true
		if concurrent {
			won = e.MadeAt.After(madeAt[f])
			conflicts = append(conflicts, Conflict{Field: f, Won: won})
			if err := recordConflict(ctx, tx, id, f, v, e.MadeAt, won, cur, madeAt, changesetID); err != nil {
				return Result{}, err
			}
		}
		if !won {
			continue
		}
		if v == nil {
			delete(next, f)
		} else {
			next[f] = *v
		}
		if e.MadeAt.After(madeAt[f]) {
			madeAt[f] = e.MadeAt
		}
		changed = append(changed, f)
	}

	// A delete loses as a whole if someone improved the place after the
	// deleter decided (newer made_at on any field changed since base).
	if e.Op == OpDelete {
		for f := range cur {
			if base[f] != cur[f] && madeAt[f].After(e.MadeAt) {
				return Result{Conflicts: []Conflict{{Field: "status", Won: false}}},
					reject("place was changed after this delete was made")
			}
		}
	}
	if e.Op == OpModify && cur["status"] == `"deleted"` && next["status"] == `"deleted"` {
		return Result{Conflicts: conflicts}, reject("place was deleted after this edit was made")
	}

	if len(changed) == 0 {
		return Result{Status: "unchanged", PlaceID: &id, Rev: rev, Conflicts: conflicts}, nil
	}
	if err := validate(ctx, tx, id, next, cur); err != nil {
		return Result{Conflicts: conflicts}, err
	}
	if err := write(ctx, tx, id, rev+1, next, madeAt, changed, user, changesetID, e.MadeAt, false, e.revertsRev); err != nil {
		return Result{}, err
	}
	return Result{Status: "applied", PlaceID: &id, Rev: rev + 1, Conflicts: conflicts}, nil
}

func equal(v *string, cur string, curOK bool) bool {
	if v == nil {
		return !curOK
	}
	return curOK && *v == cur
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func recordConflict(ctx context.Context, tx pgx.Tx, id uuid.UUID, field string, incoming *string,
	incomingAt time.Time, won bool, cur fields, madeAt map[string]time.Time, changesetID int64) error {
	var curVal, inVal *string
	if v, ok := cur[field]; ok {
		curVal = &v
	}
	inVal = incoming
	var curAt *time.Time
	if t, ok := madeAt[field]; ok && !t.IsZero() {
		curAt = &t
	}
	_, err := tx.Exec(ctx, `INSERT INTO core.edit_conflict
		(place_id, field, incoming_value, incoming_made_at, incoming_won, current_value, current_made_at, changeset_id)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6::jsonb, $7, $8)`,
		id, field, inVal, incomingAt, won, curVal, curAt, changesetID)
	return err
}

// ---- reading and writing places as flat fields ----

const stateCols = `kind, name, ST_X(geom), ST_Y(geom), parent_id, status, attrs, osm_type, osm_id`

func scanState(row pgx.Row, extra ...any) (fields, error) {
	var (
		kind, status  string
		name, osmType *string
		lon, lat      *float64
		parent        *uuid.UUID
		attrs         map[string]json.RawMessage
		osmID         *int64
	)
	dest := append([]any{&kind, &name, &lon, &lat, &parent, &status, &attrs, &osmType, &osmID}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	f := fields{"kind": jsonString(kind), "status": jsonString(status)}
	if name != nil {
		f["name"] = jsonString(*name)
	}
	if lon != nil && lat != nil {
		f["geom"] = geomJSON(*lat, *lon)
	}
	if parent != nil {
		f["parent_id"] = jsonString(parent.String())
	}
	if osmType != nil && osmID != nil {
		f["osm"] = osmJSON(*osmType, *osmID)
	}
	for k, v := range attrs {
		f["attrs."+k] = canonical(v)
	}
	return f, nil
}

func loadCurrent(ctx context.Context, tx pgx.Tx, id uuid.UUID) (fields, int, map[string]time.Time, uuid.UUID, error) {
	var rev int
	var madeAtRaw map[string]time.Time
	var createdBy *uuid.UUID
	f, err := scanState(tx.QueryRow(ctx, `SELECT `+stateCols+`, rev, field_made_at, created_by FROM (
		SELECT p.*, l.osm_type, l.osm_id FROM core.place p
		LEFT JOIN link.place_osm l ON l.place_id = p.id WHERE p.id = $1 FOR UPDATE OF p) x`, id),
		&rev, &madeAtRaw, &createdBy)
	if err != nil {
		return nil, 0, nil, uuid.Nil, err
	}
	if madeAtRaw == nil {
		madeAtRaw = map[string]time.Time{}
	}
	var cb uuid.UUID
	if createdBy != nil {
		cb = *createdBy
	}
	return f, rev, madeAtRaw, cb, nil
}

func loadRevision(ctx context.Context, tx pgx.Tx, id uuid.UUID, rev int) (fields, error) {
	return scanState(tx.QueryRow(ctx, `SELECT `+stateCols+` FROM core.place_revision WHERE place_id = $1 AND rev = $2`, id, rev))
}

func write(ctx context.Context, tx pgx.Tx, id uuid.UUID, rev int, f fields, madeAt map[string]time.Time,
	changed []string, user User, changesetID int64, editMadeAt time.Time, isNew bool, revertsRev *int) error {
	var (
		kind, status string
		name         *string
		lon, lat     *float64
		parent       *uuid.UUID
		osmType      *string
		osmID        *int64
	)
	json.Unmarshal([]byte(f["kind"]), &kind)
	json.Unmarshal([]byte(f["status"]), &status)
	if v, ok := f["name"]; ok {
		json.Unmarshal([]byte(v), &name)
	}
	if v, ok := f["geom"]; ok {
		var g struct{ Lat, Lon float64 }
		json.Unmarshal([]byte(v), &g)
		lat, lon = &g.Lat, &g.Lon
	}
	if v, ok := f["parent_id"]; ok {
		json.Unmarshal([]byte(v), &parent)
	}
	if v, ok := f["osm"]; ok {
		var o osmRef
		json.Unmarshal([]byte(v), &o)
		t := o.letter()
		osmType, osmID = &t, &o.ID
	}
	attrs := map[string]json.RawMessage{}
	for k, v := range f {
		if a, ok := strings.CutPrefix(k, "attrs."); ok {
			attrs[a] = json.RawMessage(v)
		}
	}
	// Only keep made_at for fields that exist.
	ma := map[string]time.Time{}
	for k, t := range madeAt {
		if _, ok := f[k]; ok || k == "status" {
			ma[k] = t
		}
	}
	sort.Strings(changed)

	geom := "CASE WHEN $4::float8 IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint($4::float8, $5::float8), 4326) END"
	if isNew {
		if _, err := tx.Exec(ctx, `INSERT INTO core.place
			(id, kind, name, geom, parent_id, attrs, status, rev, created_by, field_made_at)
			VALUES ($1, $2, $3, `+geom+`, $6, $7, $8, $9, $10, $11)`,
			id, kind, name, lon, lat, parent, attrs, status, rev, user.ID, ma); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE core.place SET kind = $2, name = $3, geom = `+geom+`,
			parent_id = $6, attrs = $7, status = $8, rev = $9, field_made_at = $10, updated_at = now()
			WHERE id = $1`,
			id, kind, name, lon, lat, parent, attrs, status, rev, ma); err != nil {
			return err
		}
	}

	if slices.Contains(changed, "osm") {
		if _, err := tx.Exec(ctx, "DELETE FROM link.place_osm WHERE place_id = $1", id); err != nil {
			return err
		}
		if osmType != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO link.place_osm (place_id, osm_type, osm_id, checked_at)
				VALUES ($1, $2, $3, now())`, id, *osmType, *osmID); err != nil {
				return err
			}
		}
	}

	_, err := tx.Exec(ctx, `INSERT INTO core.place_revision
		(place_id, rev, kind, name, geom, parent_id, attrs, status, osm_type, osm_id, changeset_id, made_at, changed, reverts_rev)
		VALUES ($1, $2, $3, $4, `+strings.NewReplacer("$4", "$5", "$5", "$6").Replace(geom)+`, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		id, rev, kind, name, lon, lat, parent, attrs, status, osmType, osmID, changesetID, editMadeAt, changed, revertsRev)
	return err
}

// ---- validation ----

func validate(ctx context.Context, tx pgx.Tx, id uuid.UUID, next, cur fields) error {
	var kind string
	json.Unmarshal([]byte(next["kind"]), &kind)
	if kind == "" {
		return reject("kind is required")
	}
	var ok bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM core.kind WHERE name = $1)", kind).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return reject("unknown kind %q", kind)
	}
	_, hasGeom := next["geom"]
	_, hasOSM := next["osm"]
	if !hasGeom && !hasOSM {
		return reject("a place needs a position (geom) or an OSM link (osm)")
	}

	// Attributes: all of them when the kind changes, else the changed ones.
	kindChanged := cur == nil || cur["kind"] != next["kind"]
	for _, k := range sortedKeys(next) {
		a, isAttr := strings.CutPrefix(k, "attrs.")
		if !isAttr || (!kindChanged && cur[k] == next[k]) {
			continue
		}
		if err := validateAttr(kind, a, json.RawMessage(next[k])); err != nil {
			return rejectError{err.Error()}
		}
		// A photo must be one of this place's. Only checked when set, so a
		// later kind change isn't refused over a photo deleted since.
		if attrSpecs[a].typ == tPhoto && (cur == nil || cur[k] != next[k]) {
			var photo string
			json.Unmarshal([]byte(next[k]), &photo)
			var ok bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM core.photo WHERE id = $1 AND place_id = $2)",
				photo, id).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return reject("attrs.%s: no photo %s on this place", a, photo)
			}
		}
	}

	if p, ok := next["parent_id"]; ok && (cur == nil || cur["parent_id"] != p) {
		var parent uuid.UUID
		json.Unmarshal([]byte(p), &parent)
		if parent == id {
			return reject("a place cannot be its own parent")
		}
		// Walk up from the parent: it must be active and must not lead back here.
		at := parent
		for depth := 0; ; depth++ {
			var status string
			var up *uuid.UUID
			err := tx.QueryRow(ctx, "SELECT status, parent_id FROM core.place WHERE id = $1", at).Scan(&status, &up)
			if errors.Is(err, pgx.ErrNoRows) {
				return reject("parent %s not found", at)
			}
			if err != nil {
				return err
			}
			if at == parent && status != "active" {
				return reject("parent %s is deleted", parent)
			}
			if up == nil {
				break
			}
			if *up == id || depth > 20 {
				return reject("parent_id would create a loop")
			}
			at = *up
		}
	}

	if o, ok := next["osm"]; ok && (cur == nil || cur["osm"] != o) {
		var ref osmRef
		json.Unmarshal([]byte(o), &ref)
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM osm.feature WHERE osm_type = $1 AND osm_id = $2)",
			ref.letter(), ref.ID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return reject("OSM %s %d is not in our OSM data", ref.Type, ref.ID)
		}
		var other uuid.UUID
		err := tx.QueryRow(ctx, "SELECT place_id FROM link.place_osm WHERE osm_type = $1 AND osm_id = $2 AND place_id <> $3",
			ref.letter(), ref.ID, id).Scan(&other)
		if err == nil {
			return reject("OSM %s %d is already linked to place %s", ref.Type, ref.ID, other)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return nil
}

// ---- parsing the "set" object ----

type osmRef struct {
	Type string `json:"type"`
	ID   int64  `json:"id"`
}

func (o osmRef) letter() string {
	return map[string]string{"node": "N", "way": "W", "relation": "R"}[o.Type]
}

// parseSet turns a client's set object into canonical field values.
// A nil value means "remove this field".
func parseSet(set map[string]json.RawMessage) (map[string]*string, error) {
	out := map[string]*string{}
	put := func(k, v string) { out[k] = &v }
	for k, raw := range set {
		isNull := string(raw) == "null"
		switch k {
		case "kind":
			var s string
			if json.Unmarshal(raw, &s) != nil || s == "" {
				return nil, reject("kind must be a string")
			}
			put(k, jsonString(s))
		case "name":
			if isNull {
				out[k] = nil
				continue
			}
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return nil, reject("name must be a string or null")
			}
			s = strings.TrimSpace(s)
			if s == "" || len([]rune(s)) > 200 {
				return nil, reject("name must be 1 to 200 characters")
			}
			put(k, jsonString(s))
		case "geom":
			if isNull {
				out[k] = nil
				continue
			}
			var g struct{ Lat, Lon *float64 }
			if json.Unmarshal(raw, &g) != nil || g.Lat == nil || g.Lon == nil ||
				*g.Lat < -90 || *g.Lat > 90 || *g.Lon < -180 || *g.Lon > 180 {
				return nil, reject(`geom must be {"lat": .., "lon": ..} in degrees, or null`)
			}
			put(k, geomJSON(*g.Lat, *g.Lon))
		case "parent_id":
			if isNull {
				out[k] = nil
				continue
			}
			var u uuid.UUID
			if json.Unmarshal(raw, &u) != nil {
				return nil, reject("parent_id must be a uuid or null")
			}
			put(k, jsonString(u.String()))
		case "osm":
			if isNull {
				out[k] = nil
				continue
			}
			var o osmRef
			if json.Unmarshal(raw, &o) != nil || o.letter() == "" || o.ID <= 0 {
				return nil, reject(`osm must be {"type": "node"|"way"|"relation", "id": ..} or null`)
			}
			put(k, osmJSON(o.letter(), o.ID))
		case "attrs":
			var m map[string]json.RawMessage
			if json.Unmarshal(raw, &m) != nil || m == nil {
				return nil, reject("attrs must be an object")
			}
			for a, v := range m {
				if string(v) == "null" {
					out["attrs."+a] = nil
				} else {
					put("attrs."+a, canonical(v))
				}
			}
		default:
			return nil, reject("unknown field %q in set", k)
		}
	}
	return out, nil
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// geomJSON rounds to 7 decimals (~1 cm) so equal positions compare equal.
func geomJSON(lat, lon float64) string {
	r := func(f float64) float64 { return math.Round(f*1e7) / 1e7 }
	b, _ := json.Marshal(map[string]float64{"lat": r(lat), "lon": r(lon)})
	return string(b)
}

// OSMRef is the osm field's value for an element: letter N, W or R.
func OSMRef(letter string, id int64) string { return osmJSON(letter, id) }

func osmJSON(letter string, id int64) string {
	t := map[string]string{"N": "node", "W": "way", "R": "relation"}[letter]
	b, _ := json.Marshal(osmRef{Type: t, ID: id})
	return string(b)
}

// canonical re-encodes JSON so equal values have equal text (sorted keys).
func canonical(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Rejected reports whether err is an edit the caller may not make, and why.
func Rejected(err error) (string, bool) {
	var rej rejectError
	if errors.As(err, &rej) {
		return rej.msg, true
	}
	return "", false
}
