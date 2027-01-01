// The platform's rank route on the internal listener: battle points for one player.
//
// A match ends in the Matchmaker, and what that is worth to a player is a delta of points
// for one battle rule type. This is the route that applies it. It names the player, which a
// player-plane route never does; the caller is a service with session_matchmaker.key, not a
// player, and the route is on SESSION_INTERNAL_ADDR where no gateway points.
//
// The key in the body is the caller's name for the award — a match id — and it is what makes
// a retry safe: the same key for the same player and rule type awards once, and the answer
// says whether this call changed anything. A caller that fails partway through a roster
// therefore retries the whole set, and only the awards it had not reached apply.

package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// RankAwardPattern is the writer's route on the internal listener. Like the Allocator's
// callback it is not in Routes(): that table is the public listener's, and no gateway can
// reach this one.
const RankAwardPattern = "POST /internal/session/rank/awards"

// RankBoardPattern is the board's read on the internal listener: one page of every listed
// player's points for one battle rule type.
//
// It is on the internal plane because the answer names other players, which no player route
// does — the player plane's own board lists the same rows, but it also decides who may see
// them. A service reading it is the game server that awards the points, and it wants the
// unnamed players too, so named_only defaults to false here and to true there.
const RankBoardPattern = "GET /internal/session/rank/board"

// RankPlayerPattern is the per-player read on the internal listener: one named player's
// standing in every battle rule type.
//
// Why it exists: a game server renders another player's profile card, and the card shows that
// player's standing per rule type. The player plane never names another player (GET /rank
// is the token's subject only), so the read that does lives here, behind
// session_matchmaker.key like the board and the award, and on the listener no gateway
// reaches. It is a read; it changes nothing.
const RankPlayerPattern = "GET /internal/session/rank/players/{player_id}"

// maxRankAwardBody bounds {"player_id","rule_type","delta","key"}.
const maxRankAwardBody = 1 << 12

// maxAwardKeyLength is the award table's own limit on a key, checked here so a key that
// could not be stored is a 400 that names the field rather than a 500 from Postgres.
const maxAwardKeyLength = 200

// maxRankDelta bounds one award. A match is worth tens or hundreds of points; a delta near
// this is a unit error or an extra digit in the caller, and it is refused rather than
// stored, because nothing downstream would notice a wrong number.
const maxRankDelta = rank.MaxDelta

// rankAwardBody is the body of POST /internal/session/rank/awards.
//
// Exactly one of delta and outcome is given. delta is points the caller computed; outcome is
// the name of one the rule type's session.rank policy declares, and the delta is the
// policy's. Both are pointers/strings so "absent" is told from "0".
type rankAwardBody struct {
	PlayerID string `json:"player_id"`
	RuleType string `json:"rule_type"`
	Delta    *int   `json:"delta"`
	Outcome  string `json:"outcome"`
	Key      string `json:"key"`
}

// rankAwardResponse is the row after the award, and whether this call changed it. applied is
// false for a replay of a key already applied, which is a success: the caller learns the
// award is in force and that it did not count twice.
type rankAwardResponse struct {
	PlayerID string `json:"player_id"`
	RuleType string `json:"rule_type"`
	Points   int    `json:"points"`
	Tier     string `json:"tier"`
	Applied  bool   `json:"applied"`
	// Outcome echoes the outcome the call named; absent for an award by delta.
	Outcome string `json:"outcome,omitempty"`
}

// AwardRankPoints serves POST /internal/session/rank/awards. It answers 200 with the row
// whether or not this call changed it; 400 for a body outside the contract or a rule type
// the policy does not name; 404 player_not_found for a player with no profile, which is a
// caller mistake and not something a retry fixes; 500 when the store fails, which a retry
// may.
func (h *Handlers) AwardRankPoints(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	var body rankAwardBody
	if !decodeBody(w, r, maxRankAwardBody, &body) {
		return
	}

	playerID, err := uuid.Parse(body.PlayerID)
	if err != nil || playerID == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	key := body.Key
	if strings.TrimSpace(key) == "" {
		WriteError(w, r, http.StatusBadRequest, "missing_key",
			"key is required: it is what makes a retried award apply once, and a match id is what it should be")
		return
	}
	if len(key) > maxAwardKeyLength {
		WriteError(w, r, http.StatusBadRequest, "invalid_key",
			"key is longer than the 200 characters an award is stored under")
		return
	}
	if (body.Delta == nil) == (body.Outcome == "") {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			"give exactly one of delta (points you computed) and outcome (a name the rule type's policy declares)")
		return
	}
	if body.Delta != nil && (*body.Delta > maxRankDelta || *body.Delta < -maxRankDelta) {
		WriteError(w, r, http.StatusBadRequest, "invalid_delta",
			"delta is outside the range one award may move a player")
		return
	}

	table := h.rankTable()
	if !table.KnowsRuleType(body.RuleType) {
		WriteError(w, r, http.StatusBadRequest, "unknown_rule_type",
			"no rank is kept for that battle rule type")
		return
	}
	delta := 0
	var upTo *int
	if body.Delta != nil {
		delta = *body.Delta
	} else {
		d, ok := table.Policy(body.RuleType).Outcomes[body.Outcome]
		if !ok {
			WriteError(w, r, http.StatusBadRequest, "unknown_outcome",
				"that outcome is not declared for the battle rule type")
			return
		}
		delta = d
		if limit, ok := table.Policy(body.RuleType).Limit(body.Outcome); ok {
			upTo = &limit
		}
	}

	out, err := h.Ranks.AwardRankPoints(r.Context(), store.RankAward{
		PlayerID: playerID,
		RuleType: body.RuleType,
		Delta:    delta,
		Key:      key,
		UpTo:     upTo,
		Outcome:  body.Outcome,
	}, *table)
	switch {
	case errors.Is(err, store.ErrRankPlayerNotFound):
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, rankAwardResponse{
		PlayerID: out.Rank.PlayerID.String(),
		RuleType: out.Rank.RuleType,
		Points:   out.Rank.Points,
		// The tier as this award left it, which is the ladder in force at the write. A read
		// derives the tier again, so the two differ only after a publish, and only until the
		// player's next award.
		Tier:    out.Rank.Tier,
		Applied: out.Applied,
		Outcome: body.Outcome,
	})
}

// RankBoard serves GET /internal/session/rank/board: one page of the ranking board for one
// battle rule type, ordered by points descending and by player_id ascending between tied
// players.
//
// It answers the rows and nothing about a caller: a service key names a service, not a
// player, so there is nobody to place. 400 for a missing or unknown rule_type and for a
// paging parameter outside the contract; 500 when the store fails, which a retry may fix.
func (h *Handlers) RankBoard(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	q, ok := h.parseRankBoardQuery(w, r, false, false)
	if !ok {
		return
	}

	rows, err := h.Ranks.RankBoard(r.Context(), q)
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, rankBoardBody{
		RuleType:  q.RuleType,
		Limit:     q.Limit,
		Offset:    q.Offset,
		NamedOnly: q.NamedOnly,
		Scope:     scopeName(q),
		Rows:      boardEntries(rows, h.rankTable(), q),
	})
}

// rankPlayerRank is one rule type on the internal read. updated_at is omitted, not null, for a
// rule type the player has no row for.
type rankPlayerRank struct {
	RuleType  string     `json:"rule_type"`
	Points    int        `json:"points"`
	Tier      string     `json:"tier"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

type rankPlayerBody struct {
	PlayerID string           `json:"player_id"`
	Ranks    []rankPlayerRank `json:"ranks"`
}

// RankPlayer serves GET /internal/session/rank/players/{player_id}: the player's points and
// tier in every rule type the ladder in force names, in its order (a rule type with no row
// reads as its start_points in their tier, with no updated_at), shaped by the same rankViews the
// player plane's GET /rank uses, so the tier is derived from the table in force and not
// read from the stored column. A rule type the ladder has since dropped but the player still
// has a row for follows the named ones, as it does on GET /rank. 400 invalid_player_id for a
// malformed id; 404 player_not_found when the id has no profile.
func (h *Handlers) RankPlayer(w http.ResponseWriter, r *http.Request) {
	if h.Ranks == nil {
		h.internalError(w, r, errors.New("no rank store configured"))
		return
	}
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	rows, err := h.Ranks.PlayerRanks(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrRankPlayerNotFound):
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	views := rankViews(rows, h.rankTable())
	out := rankPlayerBody{PlayerID: id.String(), Ranks: make([]rankPlayerRank, 0, len(views))}
	for _, v := range views {
		out.Ranks = append(out.Ranks, rankPlayerRank{RuleType: v.RuleType, Points: v.Points, Tier: v.Tier, UpdatedAt: v.UpdatedAt})
	}
	writeJSON(w, http.StatusOK, out)
}
