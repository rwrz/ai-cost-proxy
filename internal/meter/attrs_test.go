package meter

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseAttrs(t *testing.T) {
	got, dropped := ParseAttrs(" location = 3f2a9c1e-7b1d-4c55-9a51-0d2b6f1c8e77 , plan=pro ,region=sa-east-1")
	want := Attrs{"location": "3f2a9c1e-7b1d-4c55-9a51-0d2b6f1c8e77", "plan": "pro", "region": "sa-east-1"}
	if !reflect.DeepEqual(got, want) || len(dropped) != 0 {
		t.Errorf("got %v, dropped %v", got, dropped)
	}
}

func TestParseAttrsDropsWhatCannotBeStored(t *testing.T) {
	for raw, wantDropped := range map[string]string{
		"Location=x":                    "key must match",
		"tenant=other":                  "reserved",
		"note=hello world":              "value must be",
		"email=a@b.c,x=":                "value must be",
		"loc=1,loc=2":                   "repeated",
		"novalue":                       "novalue",
		"k=" + strings.Repeat("a", 129): "value must be",
	} {
		_, dropped := ParseAttrs(raw)
		if !strings.Contains(strings.Join(dropped, ";"), wantDropped) {
			t.Errorf("%q: dropped %v, want one naming %q", raw, dropped, wantDropped)
		}
	}
	// An e-mail-shaped id is allowed (@ is in the set); spaces are what free
	// text needs, and they are not.
	if got, _ := ParseAttrs("owner=a@b.c"); got["owner"] != "a@b.c" {
		t.Errorf("got %v", got)
	}
}

func TestCleanAttrsCapsKeysDeterministically(t *testing.T) {
	in := map[string]string{}
	for _, k := range strings.Split("a b c d e f g h i j k l", " ") {
		in[k] = "v"
	}
	for range 5 {
		got, dropped := CleanAttrs(in)
		if len(got) != MaxAttrs || got["k"] != "" || got["l"] != "" || len(dropped) != 2 {
			t.Fatalf("got %v, dropped %v; want a..j kept, k and l dropped", got, dropped)
		}
	}
}

// TestAttrsLimitsAreInclusive pins the edges: exactly the limit is accepted,
// one past it is not.
func TestAttrsLimitsAreInclusive(t *testing.T) {
	// A 2048-byte header is parsed; 2049 is refused before parsing.
	raw := "a=" + strings.Repeat("b", 2046)
	if _, dropped := ParseAttrs(raw); len(dropped) == 1 && strings.Contains(dropped[0], "longer than") {
		t.Errorf("a 2048-byte header was refused as too long")
	}
	if _, dropped := ParseAttrs(raw + "a"); len(dropped) != 1 || !strings.Contains(dropped[0], "longer than") {
		t.Errorf("a 2049-byte header was parsed: dropped = %v", dropped)
	}

	// A bad key of exactly 40 bytes is quoted whole; longer ones are cut.
	_, dropped := CleanAttrs(map[string]string{strings.Repeat("K", 40): "v"})
	if len(dropped) != 1 || strings.Contains(dropped[0], "…") {
		t.Errorf("a 40-byte key was truncated: %v", dropped)
	}
	_, dropped = CleanAttrs(map[string]string{strings.Repeat("K", 41): "v"})
	if len(dropped) != 1 || !strings.Contains(dropped[0], strings.Repeat("K", 40)+"…") {
		t.Errorf("a 41-byte key was not truncated: %v", dropped)
	}
}

// TestReservedAttrsAreDropped: every fixed column is refused as an attr, so
// attrs.tenant can never look like it overrides the authenticated tenant.
func TestReservedAttrsAreDropped(t *testing.T) {
	for _, k := range []string{"tenant", "user", "feature", "module", "entity_type", "entity_id", "session", "provider", "model"} {
		got, dropped := CleanAttrs(map[string]string{k: "x"})
		if got != nil || len(dropped) != 1 || !strings.Contains(dropped[0], "reserved") {
			t.Errorf("%s: kept %v, dropped %v", k, got, dropped)
		}
	}
}
