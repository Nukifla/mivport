package edit

import (
	"encoding/json"
	"testing"
)

func TestAttrKinds(t *testing.T) {
	for k, s := range attrSpecs {
		if s.kinds == nil && k != "description" && k != "banner_photo" {
			t.Errorf("%s: no kinds; only description and banner_photo may fit all kinds", k)
		}
	}
	for _, c := range []struct {
		kind, key, val string
		ok             bool
	}{
		{"other", "description", `"x"`, true},
		{"atm", "banner_photo", `"6f1c1e5e-3b8a-4f0e-9a61-2d3c4b5a6978"`, true},
		{"atm", "banner_photo", `"x"`, false},
		{"other", "website", `"x"`, false},
		{"atm", "vhf", `"16"`, false},
		{"bakery", "key_required", `true`, false},
		{"marina", "vhf", `"16"`, true},
		{"marina", "diesel", `true`, true},
		{"toilets", "fee", `true`, true},
		{"anchorage", "phone", `"1"`, false},
		{"mooring", "phone", `"1"`, false},
		{"supermarket", "fee", `true`, false},
		{"fuel", "payment", `["card", "honesty_box"]`, true},
		{"anchorage", "access", `"public"`, false},
		{"anchorage", "buoys", `3`, false},
		{"anchorage", "capacity", `10`, false},
		{"anchorage", "max_length_m", `15`, false},
		{"anchorage", "holding", `"good"`, true},
		{"mooring", "buoys", `3`, false},
		{"mooring", "max_length_m", `15`, true},
		{"marina", "berths", `40`, false},
		{"marina", "max_draft_m", `3`, false},
		{"marina", "depth_min_m", `3`, true},
		{"marina", "protection", `{"N": "good"}`, false},
		{"mooring", "bottom", `["sand"]`, false},
		{"anchorage", "fee", `true`, true},
		{"fuel", "vhf", `"16"`, false},
		{"harbour_office", "vhf", `"16"`, true},
		{"toilets", "payment", `["honesty_box"]`, true},
		{"anchorage", "payment", `["app"]`, true},
		{"supermarket", "payment", `["card"]`, false},
		{"fuel", "diesel_price", `18.45`, true},
		{"marina", "petrol_price", `2.1`, true},
		{"fuel", "diesel_price", `-1`, false},
		{"fuel", "currency", `"NOK"`, true},
		{"fuel", "currency", `"nok"`, false},
		{"fuel", "currency", `"USD"`, true},
		{"fuel", "currency", `"XCD"`, true},
		{"fuel", "currency", `"TRY"`, true},
		{"fuel", "currency", `"NKO"`, false},
		{"fuel", "currency", `"kr"`, false},
		{"fuel", "currency", `5`, false},
		{"anchorage", "diesel_price", `18`, false},
	} {
		err := validateAttr(c.kind, c.key, json.RawMessage(c.val))
		if (err == nil) != c.ok {
			t.Errorf("%s on %s: err = %v, want ok = %v", c.key, c.kind, err, c.ok)
		}
	}
}
