package rank

import (
	"os"
	"testing"
)

// kickFlight parses the document Kick-Flight's tenant publishes, so the ladder's values are
// what these tests assert.
func kickFlight(t *testing.T) *Table {
	t.Helper()
	doc, err := os.ReadFile("../../../../kf/tenant/namespaces/session.rank.json")
	if err != nil {
		t.Fatal(err)
	}
	table, err := Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

// outcomeAward is what an award by outcome does: price it by the tier held, then apply it.
func outcomeAward(t *testing.T, table *Table, points int, outcome string) int {
	t.Helper()
	p := table.Policy("flag_flight")
	delta, ok := p.OutcomeDelta(table.TierFor(points), outcome)
	if !ok {
		t.Fatalf("outcome %q is not declared", outcome)
	}
	var upTo *int
	if limit, ok := p.Limit(outcome); ok {
		upTo = &limit
	}
	return table.Apply("flag_flight", points, delta, upTo)
}

func TestKickFlightPointsByRank(t *testing.T) {
	table := kickFlight(t)
	for _, c := range []struct {
		tier                      string
		points, win, loss         int
		afterWin, afterLoss       int
		afterRegWin, afterRegLoss int
	}{
		{"rank_1", 200, 150, -20, 350, 200, 350, 200},
		{"rank_2", 500, 130, -25, 630, 475, 630, 475},
		{"rank_3", 900, 110, -30, 1010, 870, 1010, 870},
		{"rank_4", 1400, 90, -35, 1490, 1365, 1490, 1365},
		{"rank_5", 1900, 70, -40, 1970, 1860, 1970, 1860},
		{"rank_6", 2400, 50, -45, 2450, 2355, 2450, 2355},
		// S is a protected step, and the outcome limit stops regular matches there.
		{"rank_7", 2900, 50, -50, 2950, 2900, 2900, 2900},
		{"rank_8", 3400, 45, -55, 3445, 3345, 3400, 3400},
		{"rank_9", 3900, 40, -60, 3940, 3840, 3900, 3900},
		{"rank_10", 4400, 35, -65, 4435, 4335, 4400, 4400},
		{"rank_11", 4900, 30, -70, 4930, 4830, 4900, 4900},
		{"rank_12", 5400, 25, -75, 5425, 5325, 5400, 5400},
		{"rank_13", 5900, 20, -80, 5920, 5820, 5900, 5900},
		{"rank_14", 6400, 15, -85, 6415, 6315, 6400, 6400},
		{"rank_15", 6900, 10, -90, 6910, 6810, 6900, 6900},
		{"rank_16", 7500, 5, -95, 7500, 7405, 7500, 7500},
	} {
		if got := table.TierFor(c.points); got != c.tier {
			t.Fatalf("TierFor(%d) = %s, want %s", c.points, got, c.tier)
		}
		p := table.Policy("flag_flight")
		for outcome, want := range map[string]int{"win": c.win, "loss": c.loss, "regular_win": c.win, "regular_loss": c.loss} {
			if got, _ := p.OutcomeDelta(c.tier, outcome); got != want {
				t.Errorf("%s %s is worth %d, want %d", c.tier, outcome, got, want)
			}
		}
		for outcome, want := range map[string]int{
			"win": c.afterWin, "loss": c.afterLoss,
			"regular_win": c.afterRegWin, "regular_loss": c.afterRegLoss,
		} {
			if got := outcomeAward(t, table, c.points, outcome); got != want {
				t.Errorf("%s at %d: %s leaves %d, want %d", c.tier, c.points, outcome, got, want)
			}
		}
	}
}

// The tier held before the award prices it, whichever tier the award ends in.
func TestKickFlightBoundaries(t *testing.T) {
	table := kickFlight(t)
	for _, c := range []struct {
		points  int
		outcome string
		want    int
	}{
		{499, "win", 649},          // rank_1 up into rank_2
		{510, "loss", 485},         // rank_2 down into rank_1
		{899, "regular_win", 1029}, // rank_2 up into rank_3
		{910, "regular_loss", 880}, // rank_3 down into rank_2
		{2890, "win", 2940},        // into S
		{2890, "regular_win", 2900},
		{3410, "loss", 3355}, // S+1 down into S
		{2910, "loss", 2900}, // S is protected
		{210, "loss", 200},   // floor
		{7495, "win", 7500},  // ceiling
	} {
		if got := outcomeAward(t, table, c.points, c.outcome); got != c.want {
			t.Errorf("%s at %d leaves %d, want %d", c.outcome, c.points, got, c.want)
		}
	}
}

func TestTierOutcomesFallBackToTheFlatPair(t *testing.T) {
	const base = `"rule_types":["ranked"],"tiers":[{"key":"a","min_points":0},{"key":"b","min_points":100}],"outcomes":{"win":50,"loss":-20}`
	for _, c := range []struct {
		name, doc, outcome string
		want               int
	}{
		{"no tier_outcomes", `{` + base + `}`, "win", 50},
		{"tier left out", `{` + base + `,"tier_outcomes":{"a":{"win":9}}}`, "win", 50},
		{"name left out", `{` + base + `,"tier_outcomes":{"b":{"win":9}}}`, "loss", -20},
		{"stated", `{` + base + `,"tier_outcomes":{"b":{"win":9}}}`, "win", 9},
		{"rule type override", `{` + base + `,"tier_outcomes":{"b":{"win":9}},"rules":{"ranked":{"tier_outcomes":{"b":{"win":7}}}}}`, "win", 7},
	} {
		table, err := Parse([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got, ok := table.Policy("ranked").OutcomeDelta("b", c.outcome); !ok || got != c.want {
			t.Errorf("%s: got %d, %v, want %d", c.name, got, ok, c.want)
		}
	}
	for _, bad := range []string{
		`{` + base + `,"tier_outcomes":{"c":{"win":9}}}`,
		`{` + base + `,"tier_outcomes":{"a":{"draw":9}}}`,
		`{` + base + `,"tier_outcomes":{"a":{"win":1000001}}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("Parse accepted %s", bad)
		}
	}
}
