package store

import (
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/rank"
)

// An outcome is priced by the tier held before the award, that is what the award row records,
// and a replay changes nothing even though the player now holds another tier.
func TestRankAwardPricesTheOutcomeByTheTierHeld(t *testing.T) {
	db := testDB(t)
	table, err := rank.Parse([]byte(`{"rule_types":["ranked"],
		"tiers":[{"key":"a","min_points":0},{"key":"b","min_points":100}],
		"outcomes":{"win":1,"loss":-1},
		"tier_outcomes":{"a":{"win":120},"b":{"win":30,"loss":-40}}}`))
	if err != nil {
		t.Fatal(err)
	}
	player := rankedPlayer(t, db)
	give := func(outcome, key string, flat int) RankAwardResult {
		t.Helper()
		got, err := db.AwardRankPoints(cleanupCtx(), RankAward{
			PlayerID: player, RuleType: "ranked", Delta: flat, Key: key, Outcome: outcome,
		}, *table)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	if got := give("win", "m1", 1); got.Rank.Points != 120 || got.Rank.Tier != "b" || !got.Applied {
		t.Fatalf("first win = %+v, want 120 in b", got)
	}
	if got := give("win", "m1", 1); got.Rank.Points != 120 || got.Applied {
		t.Fatalf("replay = %+v, want 120 unapplied", got)
	}
	if got := give("loss", "m2", -1); got.Rank.Points != 80 || got.Rank.Tier != "a" {
		t.Fatalf("loss = %+v, want 80 in a", got)
	}
	// Tier a states no loss, so the flat value applies.
	if got := give("loss", "m3", -1); got.Rank.Points != 79 {
		t.Fatalf("second loss = %+v, want 79", got)
	}

	var delta int
	if err := db.Pool.QueryRow(cleanupCtx(),
		`SELECT delta FROM player_rank_award WHERE player_id = $1 AND award_key = 'm1'`,
		player.String()).Scan(&delta); err != nil {
		t.Fatal(err)
	}
	if delta != 120 {
		t.Fatalf("recorded delta = %d, want 120", delta)
	}
}
