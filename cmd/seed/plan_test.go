package main

import (
	"math/rand/v2"
	"testing"
	"time"
)

// TestEveryUserCallCarriesAStablePlan: the demo shows spend by a
// caller-defined attr, which only works if every call with a user carries one
// and a user never changes plan between calls. Calls without a user (batch
// jobs) carry none, as they would in a real product.
func TestEveryUserCallCarriesAStablePlan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	h := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	events := hour(r, h, h.Add(-24*time.Hour), h.Add(time.Hour), 20)

	planOfUser := map[string]string{}
	seen := map[string]bool{}
	var withoutUser int
	for _, e := range events {
		plan, has := e.attrs["plan"]
		if e.user == "" {
			withoutUser++
			if has {
				t.Fatalf("a call without a user has plan %q", plan)
			}
			continue
		}
		if !has {
			t.Fatalf("a call by %s has no plan", e.user)
		}
		if prev, ok := planOfUser[e.user]; ok && prev != plan {
			t.Fatalf("%s changed plan: %s then %s", e.user, prev, plan)
		}
		planOfUser[e.user] = plan
		seen[plan] = true
	}
	if withoutUser == 0 {
		t.Error("no batch call in the sample: the no-plan case went untested")
	}
	for _, p := range []string{"free", "pro", "team"} {
		if !seen[p] {
			t.Errorf("no user on plan %s among %d users", p, len(planOfUser))
		}
	}
}
