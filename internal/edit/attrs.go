package edit

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/currency"
)

// Attribute registry: the kind-specific fields stored in place.attrs.
// Unknown keys, and keys on kinds they are not for, are rejected.

type attrType int

const (
	tString attrType = iota
	tInt
	tNumber
	tBool
	tEnum      // one of values
	tEnumList  // list of values
	tWindGrade // {"N": grade, ..., "NW": grade}
	tCurrency  // ISO 4217 code, upper case, e.g. "NOK"
	tPhoto     // id of one of this place's photos (checked in validate)
)

type attrSpec struct {
	typ    attrType
	maxLen int      // tString
	min    float64  // tInt, tNumber
	max    float64  // tInt, tNumber
	values []string // tEnum, tEnumList; grades for tWindGrade
	kinds  []string // kinds that may use it; nil = all
}

// Kind groups, as in core.kind.grp. Every attribute names the kinds it is
// for, so editors only offer what fits; only description and banner_photo
// fit all kinds.
// Kept deliberately short: anything rarer belongs in the description.
var (
	harbourKinds  = []string{"marina", "harbour"}
	facilityKinds = []string{"water", "electricity", "toilets", "showers", "laundry"}
	serviceKinds  = []string{"fuel", "harbour_office", "customs", "pump_out", "waste_disposal", "slipway",
		"boat_hoist", "boatyard", "sailmaker", "chandlery", "boat_shop", "club"}
	shoreKinds = []string{"supermarket", "convenience", "bakery", "hardware", "pharmacy", "hospital",
		"post_office", "bank", "atm", "restaurant", "cafe", "pub"}

	contactKinds = kinds(harbourKinds, serviceKinds, shoreKinds)
	accessKinds  = kinds(harbourKinds, []string{"mooring"}, facilityKinds)
	feeKinds     = kinds(harbourKinds, []string{"anchorage", "mooring"}, facilityKinds,
		[]string{"pump_out", "waste_disposal", "slipway", "boat_hoist"})
	payKinds     = kinds(feeKinds, []string{"fuel"}) // anything paid for
	fuelKinds    = kinds(harbourKinds, []string{"fuel"})
	depthKinds   = kinds(harbourKinds, []string{"anchorage", "mooring"})
	shelterKinds = []string{"anchorage", "mooring"}

	Grades      = []string{"good", "fair", "poor", "none"}
	WindSectors = []string{"N", "NE", "E", "SE", "S", "SW", "W", "NW"}
)

func kinds(groups ...[]string) []string { return slices.Concat(groups...) }

var attrSpecs = map[string]attrSpec{
	// Any kind
	"description": {typ: tString, maxLen: 5000},
	// The photo shown as the place's banner; without it, the first uploaded.
	"banner_photo": {typ: tPhoto},

	// General
	"website":       {typ: tString, maxLen: 500, kinds: contactKinds},
	"phone":         {typ: tString, maxLen: 50, kinds: contactKinds},
	"opening_hours": {typ: tString, maxLen: 255, kinds: contactKinds}, // OSM opening_hours syntax
	"vhf":           {typ: tString, maxLen: 20, kinds: kinds(harbourKinds, []string{"harbour_office"})},
	"access":        {typ: tEnum, values: []string{"public", "customers", "members", "private"}, kinds: accessKinds},
	"fee":           {typ: tBool, kinds: feeKinds},
	"payment":       {typ: tEnumList, values: []string{"cash", "card", "app", "machine", "harbour_office", "honesty_box"}, kinds: payKinds},

	// Harbours
	"max_length_m": {typ: tNumber, min: 0, max: 500, kinds: kinds(harbourKinds, []string{"mooring"})},
	"electricity":  {typ: tBool, kinds: harbourKinds},
	"water":        {typ: tBool, kinds: harbourKinds},
	"wifi":         {typ: tBool, kinds: harbourKinds},

	// Depth and shelter
	"depth_min_m": {typ: tNumber, min: 0, max: 500, kinds: depthKinds},
	"depth_max_m": {typ: tNumber, min: 0, max: 500, kinds: depthKinds},
	"protection":  {typ: tWindGrade, values: Grades, kinds: shelterKinds},
	"bottom":      {typ: tEnumList, values: []string{"sand", "mud", "clay", "weed", "rock", "shingle", "gravel", "coral"}, kinds: []string{"anchorage"}},
	"holding":     {typ: tEnum, values: []string{"good", "fair", "poor"}, kinds: []string{"anchorage"}},

	// Fuel (also a harbour's fuel dock)
	// Prices are per litre, in currency. Responses say when each was set
	// (attrs_set_at, internal/api/query.go).
	"diesel":       {typ: tBool, kinds: fuelKinds},
	"petrol":       {typ: tBool, kinds: fuelKinds},
	"diesel_price": {typ: tNumber, min: 0, max: 1000, kinds: fuelKinds},
	"petrol_price": {typ: tNumber, min: 0, max: 1000, kinds: fuelKinds},
	"currency":     {typ: tCurrency, kinds: fuelKinds},
}

var attrKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// validateAttr checks one attribute value (already JSON) for a kind.
func validateAttr(kind, key string, raw json.RawMessage) error {
	spec, ok := attrSpecs[key]
	if !ok || !attrKeyRe.MatchString(key) {
		return fmt.Errorf("attrs.%s: unknown attribute", key)
	}
	if spec.kinds != nil && !slices.Contains(spec.kinds, kind) {
		return fmt.Errorf("attrs.%s: not used for kind %q", key, kind)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("attrs.%s: %v", key, err)
	}
	bad := func(want string) error { return fmt.Errorf("attrs.%s: must be %s", key, want) }
	switch spec.typ {
	case tString:
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" || len([]rune(s)) > spec.maxLen {
			return bad(fmt.Sprintf("a non-empty string of at most %d characters", spec.maxLen))
		}
	case tInt, tNumber:
		f, ok := v.(float64)
		if !ok || f < spec.min || f > spec.max || (spec.typ == tInt && f != float64(int64(f))) {
			return bad(fmt.Sprintf("a number between %g and %g", spec.min, spec.max))
		}
	case tBool:
		if _, ok := v.(bool); !ok {
			return bad("true or false")
		}
	case tEnum:
		s, ok := v.(string)
		if !ok || !slices.Contains(spec.values, s) {
			return bad("one of " + strings.Join(spec.values, ", "))
		}
	case tEnumList:
		list, ok := v.([]any)
		if !ok || len(list) == 0 {
			return bad("a non-empty list of " + strings.Join(spec.values, ", "))
		}
		seen := map[string]bool{}
		for _, item := range list {
			s, ok := item.(string)
			if !ok || !slices.Contains(spec.values, s) || seen[s] {
				return bad("a list of distinct values from " + strings.Join(spec.values, ", "))
			}
			seen[s] = true
		}
	case tPhoto:
		s, ok := v.(string)
		if _, err := uuid.Parse(s); !ok || err != nil {
			return bad("a photo id")
		}
	case tCurrency:
		s, ok := v.(string)
		if !ok {
			return bad("an ISO 4217 currency code like \"NOK\"")
		}
		if u, err := currency.ParseISO(s); err != nil || u.String() != s {
			return bad("an ISO 4217 currency code like \"NOK\"")
		}
	case tWindGrade:
		m, ok := v.(map[string]any)
		if !ok || len(m) == 0 {
			return bad("an object like {\"N\": \"good\", \"SW\": \"poor\"}")
		}
		for dir, g := range m {
			s, ok := g.(string)
			if !slices.Contains(WindSectors, dir) || !ok || !slices.Contains(spec.values, s) {
				return bad("sectors " + strings.Join(WindSectors, ",") + " graded " + strings.Join(spec.values, ", "))
			}
		}
	}
	return nil
}

// AttrInfo describes one attribute for clients (GET /v1/attrs).
type AttrInfo struct {
	Key    string   `json:"key"`
	Type   string   `json:"type"` // string, int, number, bool, enum, enum_list, wind_grade, currency, photo
	MaxLen int      `json:"max_len,omitempty"`
	Min    *float64 `json:"min,omitempty"`
	Max    *float64 `json:"max,omitempty"`
	Values []string `json:"values,omitempty"`  // enum, enum_list; grades for wind_grade
	Kinds  []string `json:"kinds,omitempty"`   // empty = any kind
	Keys   []string `json:"sectors,omitempty"` // wind_grade: the 8 sectors
}

// Attrs lists the attribute registry, sorted by key.
func Attrs() []AttrInfo {
	names := map[attrType]string{tString: "string", tInt: "int", tNumber: "number", tBool: "bool",
		tEnum: "enum", tEnumList: "enum_list", tWindGrade: "wind_grade", tCurrency: "currency", tPhoto: "photo"}
	var out []AttrInfo
	for _, k := range sortedKeys(attrSpecs) {
		s := attrSpecs[k]
		a := AttrInfo{Key: k, Type: names[s.typ], MaxLen: s.maxLen, Values: s.values, Kinds: s.kinds}
		if s.typ == tInt || s.typ == tNumber {
			lo, hi := s.min, s.max
			a.Min, a.Max = &lo, &hi
		}
		if s.typ == tWindGrade {
			a.Keys = WindSectors
		}
		out = append(out, a)
	}
	return out
}
