// Rank: a player's battle points per battle rule type. The ladder those points are read
// against is internal/rank; this file owns the rows.
//
// A row exists only once points have been awarded, so ErrRankNotFound means "nothing has
// been awarded for this rule type yet", not "no such player". The API answers that as the
// rule type's start_points (session.rank; 0 unless a game tunes it) in the tier those points
// fall in, which is what a player who has never played has.
//
// A write is a delta plus the key the caller says it is — a match id — and it runs in one
// transaction: check the player has a profile, claim the key, lock the player's row and add
// the delta, clamped to the rule type's floor and ceiling, recomputing the tier. A replay of the key claims nothing,
// changes nothing and says so. Two awards for one player from different matches contend on
// the row lock, so the sum is the sum of both rather than whichever wrote last.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
)

var (
	// ErrRankNotFound: the player has no row for that rule type, because nothing has been
	// awarded yet. A read answers zero points in the lowest tier.
	ErrRankNotFound = errors.New("store: no rank for that player and rule type")

	// ErrRankPlayerNotFound: the player the caller named has no profile, so there is nobody
	// to award. It is the check a foreign key to player_profile would make, made here so the
	// caller is told what it got wrong.
	ErrRankPlayerNotFound = errors.New("store: no profile for the player named")
)

// Rank is one player_rank row.
type Rank struct {
	PlayerID uuid.UUID
	RuleType string
	Points   int
	// Tier is the step the points fell in when the row was last written. A read derives the
	// tier from the ladder in force instead, so a published change applies at once; see the
	// migration.
	Tier      string
	UpdatedAt time.Time
}

// RankAward is one award to apply. Key is the caller's name for it (a match id), and two
// calls with the same key for the same player and rule type are one award.
type RankAward struct {
	PlayerID uuid.UUID
	RuleType string
	Delta    int
	Key      string
	// UpTo, when set, is the outcome's limit (rank.Policy.OutcomeLimits): a player at or above
	// it is not moved, and one below it is moved no further than it.
	UpTo *int
	// Outcome is the name the caller reported, empty for an award by delta. When the policy's
	// tier_outcomes prices it for the tier the player holds, that replaces Delta.
	Outcome string
}

// RankAwardResult is a row after the award, and whether this call changed it. Applied is
// false for a replay of a key already claimed, which is not an error: it is what makes a
// retried match result safe.
type RankAwardResult struct {
	Rank    Rank
	Applied bool
}

// PlayerRanks is ListRanks for a player a service names: ErrRankPlayerNotFound when no profile
// exists for the id, so "has not played" (an empty list) is told apart from "is nobody".
func (d *DB) PlayerRanks(ctx context.Context, playerID uuid.UUID) ([]Rank, error) {
	var exists bool
	if err := d.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM player_profile WHERE player_id = $1)`,
		playerID.String()).Scan(&exists); err != nil {
		return nil, fmt.Errorf("store: look up the player: %w", err)
	}
	if !exists {
		return nil, ErrRankPlayerNotFound
	}
	return d.ListRanks(ctx, playerID)
}

// ListRanks returns every row the player has, ordered by rule type. No rows is not an
// error: it is a player who has not played yet.
func (d *DB) ListRanks(ctx context.Context, playerID uuid.UUID) ([]Rank, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT player_id, rule_type, points, tier, updated_at
		   FROM player_rank
		  WHERE player_id = $1
		  ORDER BY rule_type`,
		playerID.String())
	if err != nil {
		return nil, fmt.Errorf("store: read ranks: %w", err)
	}
	defer rows.Close()

	var out []Rank
	for rows.Next() {
		var r Rank
		if err := rows.Scan(&r.PlayerID, &r.RuleType, &r.Points, &r.Tier, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: read rank row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read ranks: %w", err)
	}
	return out, nil
}

// GetRank returns the player's row for one rule type, or ErrRankNotFound.
func (d *DB) GetRank(ctx context.Context, playerID uuid.UUID, ruleType string) (Rank, error) {
	return rankRow(ctx, d.Pool, playerID, ruleType)
}

// querier is what rankRow needs: a pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func rankRow(ctx context.Context, q querier, playerID uuid.UUID, ruleType string) (Rank, error) {
	r := Rank{PlayerID: playerID, RuleType: ruleType}
	err := q.QueryRow(ctx,
		`SELECT points, tier, updated_at
		   FROM player_rank
		  WHERE player_id = $1 AND rule_type = $2`,
		playerID.String(), ruleType).Scan(&r.Points, &r.Tier, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rank{}, ErrRankNotFound
	}
	if err != nil {
		return Rank{}, fmt.Errorf("store: read rank: %w", err)
	}
	return r, nil
}

// RankBoardQuery is one page of the ranking board for one battle rule type.
//
// NamedOnly is what the game's ranking screen shows: a player who has chosen a name. Every
// profile carries a display_name from POST /me/init, but until the player renames it the
// name is the server's placeholder ("Player4417"), so the profile's name_changed_at is what
// tells the two apart — a player who has set their own name has a column, one who has not
// has NULL. false lists every player, placeholder names included, which is what a service
// reading the board for its own bookkeeping wants.
//
// Following restricts the board to the players Viewer follows, with the follow lists' block
// filter (blockedEitherSQL); Viewer is then required. Paging applies to the filtered set.
type RankBoardQuery struct {
	RuleType  string
	Limit     int
	Offset    int
	NamedOnly bool
	Following bool
	Viewer    uuid.UUID
	// StartPoints is the rule type's start_points: the points a player with no row holds,
	// and so where they sort. 0 is the default policy.
	StartPoints int
}

// RankBoardEntry is one line of the board. Tier is not here: it is derived from the ladder
// in force by the caller, for the reason the single-player read derives it too — a publish
// re-tiers every player on their next read.
type RankBoardEntry struct {
	PlayerID      uuid.UUID
	Points        int
	DisplayName   string
	Discriminator int
	// Position is the row's 1-based place on the FULL ladder for the rule type and named_only
	// setting. It is filled only by the following read, where it cannot be derived from the
	// page offset; the full-board read leaves it 0 and the caller uses offset+index+1.
	Position int
}

// RankStanding is where one player stands on the board: their points and their 1-based
// position. Positions are per player, not per score: two players tied on points are still
// ranked one after the other, by player_id, because that is the order the board is in and
// the screen shows a position per row.
//
// A player who has no row holds the rule type's start_points, so they stand with the rows
// that sit exactly there; see the note above rankBoardAbove.
type RankStanding struct {
	Points   int
	Position int
}

// ErrRankBoardNotListed: the player is not on the board. Either Session holds no profile for
// them, or they have not named themselves and only named players are listed.
var ErrRankBoardNotListed = errors.New("store: player is not on the rank board")

// maxBoardLimit bounds a page in the store itself, whatever the caller asked for. A page is
// a screen's worth; a limit near this is a unit error, and the caller would be walking more
// of the board than any screen shows.
const maxBoardLimit = 1000

// The board is three ordered sets read one after the other, not one set that is sorted.
//
// Every listed player holds points: the row's, or the rule type's start_points when they
// have no row. The board is those points descending with ties by player_id, and because
// every row is either above, at or below the start, that order is three ranges:
//
//   - above the start: the rows with points > start, in the order player_rank_board_idx
//     holds them: (rule_type, points DESC, player_id) — a range scan of one rule type's
//     slice of the table, which is why the index names all three columns.
//   - the unranked band: every listed player AT the start — no row, or a row that sits
//     exactly there — in player_id order, a range of player_profile's key with an
//     anti-join to drop anyone whose row is elsewhere.
//   - below the start: the rows with points < start, the index again. It is empty when the
//     start is 0, because points never go below the floor, which is never below 0.
//
// The sets are disjoint and together they are the board. That is what makes a page "as much
// of the set above as the window still has room for, then the band, then the rows below" —
// and each statement stops at LIMIT instead of sorting. One statement over the union,
// ORDER BY ... LIMIT, reads and sorts the whole population for every page, which is the
// cost this shape exists to avoid. With start_points 0 the first and second sets are the
// scored players and the zero-point band the board has always had, and the third is empty.

// rankBoardCount returns how many listed players have a row for the rule type with points
// above (cmp ">") or below (cmp "<") the start. cmp is one of those two literals, never
// caller input.
func (d *DB) rankBoardCount(ctx context.Context, q RankBoardQuery, cmp string) (int, error) {
	var n int
	err := d.Pool.QueryRow(ctx,
		`SELECT count(*)
		   FROM player_rank r
		  WHERE r.rule_type = $1
		    AND r.points `+cmp+` $3
		    AND (NOT $2::boolean
		         OR EXISTS (SELECT 1
		                      FROM player_profile p
		                     WHERE p.player_id = r.player_id
		                       AND p.name_changed_at IS NOT NULL))`,
		q.RuleType, q.NamedOnly, q.StartPoints).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count the rank board's rows %s the start: %w", cmp, err)
	}
	return n, nil
}

// rankBoardBandCount returns how many listed players are in the unranked band.
func (d *DB) rankBoardBandCount(ctx context.Context, q RankBoardQuery) (int, error) {
	var n int
	err := d.Pool.QueryRow(ctx,
		`SELECT count(*)
		   FROM player_profile p
		  WHERE (NOT $2::boolean OR p.name_changed_at IS NOT NULL)
		    AND NOT EXISTS (
		          SELECT 1
		            FROM player_rank r
		           WHERE r.player_id = p.player_id
		             AND r.rule_type = $1
		             AND r.points <> $3)`,
		q.RuleType, q.NamedOnly, q.StartPoints).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count the rank board's unranked band: %w", err)
	}
	return n, nil
}

// rankBoardRows reads one page of the rows above (cmp ">", highest first) or below (cmp
// "<", highest first too) the start, ties by player_id.
func (d *DB) rankBoardRows(ctx context.Context, q RankBoardQuery, cmp string, limit, offset int) ([]RankBoardEntry, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT p.player_id, r.points, p.display_name, p.discriminator
		   FROM player_rank r
		   JOIN player_profile p ON p.player_id = r.player_id
		  WHERE r.rule_type = $1
		    AND r.points `+cmp+` $5
		    AND (NOT $2::boolean OR p.name_changed_at IS NOT NULL)
		  ORDER BY r.points DESC, r.player_id
		  LIMIT $3 OFFSET $4`,
		q.RuleType, q.NamedOnly, limit, offset, q.StartPoints)
	if err != nil {
		return nil, fmt.Errorf("store: read the rank board's rows %s the start: %w", cmp, err)
	}
	return scanBoard(rows, limit)
}

// rankBoardUnranked reads one page of the unranked band: the listed players at the start,
// no row or a row sitting exactly there. Points are equal across the band, so it is ordered
// by player_id alone.
func (d *DB) rankBoardUnranked(ctx context.Context, q RankBoardQuery, limit, offset int) ([]RankBoardEntry, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT p.player_id, $5::integer, p.display_name, p.discriminator
		   FROM player_profile p
		  WHERE (NOT $2::boolean OR p.name_changed_at IS NOT NULL)
		    AND NOT EXISTS (
		          SELECT 1
		            FROM player_rank r
		           WHERE r.player_id = p.player_id
		             AND r.rule_type = $1
		             AND r.points <> $5)
		  ORDER BY p.player_id
		  LIMIT $3 OFFSET $4`,
		q.RuleType, q.NamedOnly, limit, offset, q.StartPoints)
	if err != nil {
		return nil, fmt.Errorf("store: read the rank board's unranked page: %w", err)
	}
	return scanBoard(rows, limit)
}

// scanBoard reads a board page's rows and closes them.
func scanBoard(rows pgx.Rows, limit int) ([]RankBoardEntry, error) {
	defer rows.Close()

	out := make([]RankBoardEntry, 0, limit)
	for rows.Next() {
		var e RankBoardEntry
		if err := rows.Scan(&e.PlayerID, &e.Points, &e.DisplayName, &e.Discriminator); err != nil {
			return nil, fmt.Errorf("store: read a rank board row: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the rank board: %w", err)
	}
	return out, nil
}

// RankBoard returns one page of the board: every listed player's points for q.RuleType,
// highest first, ties broken by player_id ascending so that a page boundary cannot move a
// row between two requests. No rows is not an error: it is a rule type nobody is listed in.
//
// The points come from player_rank and a player with no award has no row there, so the
// zero-point tail is read from player_profile — which is why a named player who has never
// played still appears, at zero points in the lowest tier, and why the board answers more rows
// than player_rank holds.
func (d *DB) RankBoard(ctx context.Context, q RankBoardQuery) ([]RankBoardEntry, error) {
	if q.RuleType == "" {
		return nil, errors.New("store: a rank board read needs a rule type")
	}
	if q.Limit <= 0 {
		return nil, errors.New("store: a rank board page needs a positive limit")
	}
	if q.Limit > maxBoardLimit {
		return nil, fmt.Errorf("store: rank board limit %d is above the %d this store serves", q.Limit, maxBoardLimit)
	}
	if q.Offset < 0 {
		return nil, errors.New("store: a rank board offset cannot be negative")
	}

	if q.Following {
		if q.Viewer == uuid.Nil() {
			return nil, errors.New("store: a following rank board needs a viewer")
		}
		return d.rankBoardFollowing(ctx, q)
	}

	// The page is a window [Offset, Offset+Limit) over above ++ band ++ below. The sizes of
	// the sets before a segment are what put the window in it; the band's is only needed
	// when something sits below it, because otherwise nothing follows the band.
	above, err := d.rankBoardCount(ctx, q, ">")
	if err != nil {
		return nil, err
	}
	below, err := d.rankBoardCount(ctx, q, "<")
	if err != nil {
		return nil, err
	}
	band := -1 // unknown, and not needed
	if below > 0 {
		if band, err = d.rankBoardBandCount(ctx, q); err != nil {
			return nil, err
		}
	}

	out := make([]RankBoardEntry, 0, q.Limit)
	if q.Offset < above {
		page, err := d.rankBoardRows(ctx, q, ">", q.Limit, q.Offset)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
	}
	if rest := q.Limit - len(out); rest > 0 && (band < 0 || max(q.Offset-above, 0) < band) {
		page, err := d.rankBoardUnranked(ctx, q, rest, max(q.Offset-above, 0))
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
	}
	if rest := q.Limit - len(out); rest > 0 && below > 0 {
		page, err := d.rankBoardRows(ctx, q, "<", rest, max(q.Offset-above-band, 0))
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
	}
	return out, nil
}

// rankBoardFollowing reads one page of the board restricted to the viewer's follows, in one
// statement. The full ladder (every listed player, with a row or at the start, in the board's order) is
// numbered with row_number() first and only then filtered, so each row carries its global
// position, and the filtered set is paged with LIMIT/OFFSET in that same order.
//
// Unlike the unfiltered board this numbers the whole ladder for the rule type, because a
// position is a function of every row ahead; player_rank_board_idx cannot avoid that (the
// unranked band comes from player_profile and the window needs the whole ordered set), so no
// new index is added. $1 is the viewer, as blockedEitherSQL requires.
func (d *DB) rankBoardFollowing(ctx context.Context, q RankBoardQuery) ([]RankBoardEntry, error) {
	rows, err := d.Pool.Query(ctx,
		`WITH ladder AS (
		   SELECT p.player_id, COALESCE(r.points, $6::integer) AS points, p.display_name, p.discriminator,
		          row_number() OVER (ORDER BY COALESCE(r.points, $6::integer) DESC, p.player_id ASC) AS position
		     FROM player_profile p
		     LEFT JOIN player_rank r
		       ON r.player_id = p.player_id AND r.rule_type = $2
		    WHERE (NOT $3::boolean OR p.name_changed_at IS NOT NULL))
		 SELECT l.player_id, l.points, l.display_name, l.discriminator, l.position
		   FROM ladder l
		   JOIN player_follow f ON f.followee_id = l.player_id AND f.follower_id = $1
		  WHERE `+blockedEitherSQL("l.player_id")+`
		  ORDER BY l.position
		  LIMIT $4 OFFSET $5`,
		q.Viewer.String(), q.RuleType, q.NamedOnly, q.Limit, q.Offset, q.StartPoints)
	if err != nil {
		return nil, fmt.Errorf("store: read the following rank board: %w", err)
	}
	defer rows.Close()
	out := make([]RankBoardEntry, 0, q.Limit)
	for rows.Next() {
		var e RankBoardEntry
		if err := rows.Scan(&e.PlayerID, &e.Points, &e.DisplayName, &e.Discriminator, &e.Position); err != nil {
			return nil, fmt.Errorf("store: read a rank board row: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the following rank board: %w", err)
	}
	return out, nil
}

// RankStanding returns where one player stands on the board for that rule type: their points,
// and the position the board would give them — 1 + the players ahead of them, where ahead
// means more points, or the same points and a lower player_id. A player with no row holds
// start, the rule type's start_points, and stands among the others who hold it.
//
// It is a count, not a stored rank: a position is a function of every row above it, and a
// column holding one would have to be rewritten for every award behind it. The counts are the
// two the board is made of — the rows ahead (a range scan of the index, no sort) and the
// listed players with no row, who all hold start and so are ahead only when start is more
// than the player's points, or level with them and of a lower id.
//
// ErrRankBoardNotListed is returned for a player with no profile, and for one who has not
// named themselves while only named players are listed: they have no position on this board.
func (d *DB) RankStanding(ctx context.Context, playerID uuid.UUID, ruleType string, namedOnly bool, start int) (RankStanding, error) {
	if ruleType == "" {
		return RankStanding{}, errors.New("store: a rank standing read needs a rule type")
	}

	var standing RankStanding
	err := d.Pool.QueryRow(ctx,
		`SELECT COALESCE(r.points, $4::integer)
		   FROM player_profile p
		   LEFT JOIN player_rank r
		     ON r.player_id = p.player_id AND r.rule_type = $2
		  WHERE p.player_id = $1
		    AND (NOT $3::boolean OR p.name_changed_at IS NOT NULL)`,
		playerID.String(), ruleType, namedOnly, start).Scan(&standing.Points)
	if errors.Is(err, pgx.ErrNoRows) {
		return RankStanding{}, ErrRankBoardNotListed
	}
	if err != nil {
		return RankStanding{}, fmt.Errorf("store: read the rank standing: %w", err)
	}

	// The rows in front: more points, or level on points and a lower id.
	var ahead int
	err = d.Pool.QueryRow(ctx,
		`SELECT count(*)
		   FROM player_rank r
		  WHERE r.rule_type = $1
		    AND (r.points > $2 OR (r.points = $2 AND r.player_id < $3))
		    AND (NOT $4::boolean
		         OR EXISTS (SELECT 1
		                      FROM player_profile p
		                     WHERE p.player_id = r.player_id
		                       AND p.name_changed_at IS NOT NULL))`,
		ruleType, standing.Points, playerID.String(), namedOnly).Scan(&ahead)
	if err != nil {
		return RankStanding{}, fmt.Errorf("store: count the rank board rows ahead: %w", err)
	}

	// The listed players with no row, all of whom hold start. None are ahead of a player
	// above it; every one is ahead of a player below it; of those level with it, the lower
	// ids are.
	if start >= standing.Points {
		var noRowAhead int
		err = d.Pool.QueryRow(ctx,
			`SELECT count(*)
			   FROM player_profile p
			  WHERE (NOT $2::boolean OR p.name_changed_at IS NOT NULL)
			    AND ($4::integer > $5::integer OR p.player_id < $1)
			    AND NOT EXISTS (
			          SELECT 1
			            FROM player_rank r
			           WHERE r.player_id = p.player_id
			             AND r.rule_type = $3)`,
			playerID.String(), namedOnly, ruleType, start, standing.Points).Scan(&noRowAhead)
		if err != nil {
			return RankStanding{}, fmt.Errorf("store: count the rank board's unranked rows ahead: %w", err)
		}
		ahead += noRowAhead
	}
	standing.Position = ahead + 1
	return standing, nil
}

// AwardRankPoints applies in to the player's row for its rule type, deriving the tier from
// table.
//
// The order inside the transaction matters. The rank row is made to exist (an insert that
// conflicts and does nothing when a concurrent award created it first) and locked
// (FOR UPDATE) before it is read, so two awards arriving at once add in sequence rather than
// one overwriting the other — including the first two awards a player ever gets, when there
// is no row yet for either to lock. An outcome priced by tier_outcomes depends on the tier
// held before the award, so its delta is chosen from the locked total. Then the key is
// claimed: a replay conflicts on the award's primary key, inserts nothing, and the answer is
// the row as it stands. The claim and the change commit together, so an award that fails
// partway leaves neither a claimed key nor a changed total.
//
// The rule type's policy (table.Policy) says where the arithmetic starts and stops: a first
// award adds to start_points rather than to zero, and the result is clamped to [floor,
// ceiling] — by default [0, no ceiling], so a penalty on a player with fewer points than it
// takes leaves them at zero rather than negative, because a ladder has a bottom and a debt
// to it means nothing. The database's CHECK (points >= 0) states the bottom for any writer
// added later; a floor can only raise it.
func (d *DB) AwardRankPoints(ctx context.Context, in RankAward, table rank.Table) (RankAwardResult, error) {
	if table.TierFor(0) == "" {
		return RankAwardResult{}, errors.New("store: the rank table has no tiers")
	}
	policy := table.Policy(in.RuleType)

	var out RankAwardResult
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM player_profile WHERE player_id = $1)`,
			in.PlayerID.String()).Scan(&exists); err != nil {
			return fmt.Errorf("store: look up the awarded player: %w", err)
		}
		if !exists {
			return ErrRankPlayerNotFound
		}

		// There has to be a row to lock before it can be locked: a first award inserts it at
		// start_points and the update below moves it. A concurrent first award conflicts here and
		// waits for this transaction, so the row it locks afterwards is the one this one
		// committed — without this, two first awards would both find no row, both insert,
		// and one would fail on the primary key instead of adding to the other.
		if _, err := tx.Exec(ctx,
			`INSERT INTO player_rank (player_id, rule_type, points, tier)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (player_id, rule_type) DO NOTHING`,
			in.PlayerID.String(), in.RuleType, policy.StartPoints, table.TierFor(policy.StartPoints)); err != nil {
			return fmt.Errorf("store: create the rank row: %w", err)
		}

		var (
			points    int
			next      int
			tier      string
			updatedAt time.Time
		)
		if err := tx.QueryRow(ctx,
			`SELECT points FROM player_rank
			  WHERE player_id = $1 AND rule_type = $2
			    FOR UPDATE`,
			in.PlayerID.String(), in.RuleType).Scan(&points); err != nil {
			return fmt.Errorf("store: lock rank: %w", err)
		}

		delta := in.Delta
		if d, ok := policy.OutcomeDelta(table.TierFor(points), in.Outcome); ok {
			delta = d
		}

		var claimed bool
		err := tx.QueryRow(ctx,
			`INSERT INTO player_rank_award (award_key, player_id, rule_type, delta)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (award_key, player_id, rule_type) DO NOTHING
			 RETURNING true`,
			in.Key, in.PlayerID.String(), in.RuleType, delta).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			// The key was already applied. The row it wrote is there, because the two are
			// one transaction.
			r, err := rankRow(ctx, tx, in.PlayerID, in.RuleType)
			if errors.Is(err, ErrRankNotFound) {
				return fmt.Errorf("store: award %q is claimed but its row is missing", in.Key)
			}
			if err != nil {
				return err
			}
			out = RankAwardResult{Rank: r, Applied: false}
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: claim the award: %w", err)
		}

		next = table.Apply(in.RuleType, points, delta, in.UpTo)
		tier = table.TierFor(next)
		if err := tx.QueryRow(ctx,
			`UPDATE player_rank
			    SET points = $3, tier = $4, updated_at = now()
			  WHERE player_id = $1 AND rule_type = $2
			RETURNING updated_at`,
			in.PlayerID.String(), in.RuleType, next, tier).Scan(&updatedAt); err != nil {
			return fmt.Errorf("store: update rank: %w", err)
		}

		out = RankAwardResult{
			Rank:    Rank{PlayerID: in.PlayerID, RuleType: in.RuleType, Points: next, Tier: tier, UpdatedAt: updatedAt},
			Applied: true,
		}
		return nil
	})
	if err != nil {
		return RankAwardResult{}, err
	}
	return out, nil
}
