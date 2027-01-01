// Package rank holds the ladder Session applies to a player's battle points.
//
// There is no rating in otomo. design/19-milestone-2-plan.md puts a skill- or
// rating-based number out of scope — "inventing one is a design of its own" — so what
// Session keeps is points a match reports and the tier those points fall in. The tier
// boundaries are policy, not code: they come from the `session.rank` Config namespace,
// read the way `session.rules` is read (Patch serves the live release's documents on its
// internal listener, and Session never talks to Config itself).
//
// The document is:
//
//	{
//	  "rule_types": ["ranked"],
//	  "tiers": [
//	    { "key": "bronze",  "min_points": 0 },
//	    { "key": "silver",  "min_points": 1000 },
//	    { "key": "gold",    "min_points": 2500 }
//	  ]
//	}
//
// rule_types is the closed set of battle rule types Session accepts an award for and lists
// on a player's read: a game publishes the ones it has, and a writer that names one the
// document does not is refused rather than given a row of its own. tiers is the ladder,
// lowest first: every tier states the points at which it begins, the first begins at zero
// so every point total has a tier, and each begins after the one before it.
//
// A game also tunes how points move, in the same document, and none of it is code:
//
//	{
//	  "rule_types": ["ranked", "casual"],
//	  "start_points": 1000,
//	  "floor": 0,
//	  "ceiling": 5000,
//	  "outcomes": { "win": 25, "loss": -15, "draw": 0 },
//	  "rules": { "casual": { "start_points": 0, "floor": 0, "outcomes": { "win": 10 } } },
//	  "tiers": [ ... ]
//	}
//
// start_points is what a player holds in a rule type before any award (default 0); floor
// and ceiling clamp every award's result (default 0 and no ceiling); outcomes name a delta
// so a game server can report what happened rather than compute points. rules overrides any
// of the four for one rule type, replacing that key wholesale. A document without these keys
// behaves exactly as it did before they existed. See Policy.
//
// tier_outcomes makes an outcome worth a different delta per tier, keyed by tier key and then
// outcome name:
//
//	"tier_outcomes": { "bronze": { "win": 30 }, "gold": { "win": 10, "loss": -25 } }
//
// The tier is the one the player holds before the award. A tier or a name it leaves out keeps
// the flat value in outcomes, which still declares every outcome there is.
//
// Until a release carries the namespace, Defaults applies, and it is deliberately one
// tier: Session invents no thresholds of its own, so every player is in the lowest tier
// while points accumulate. A game that wants tiers publishes them.
package rank

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Namespace is the Config namespace the loader reads.
const Namespace = "session.rank"

// maxTiers and maxRuleTypes bound the document. A ladder is a handful of steps and a game
// has a handful of battle rule types; anything near these is a typo or a wrong file, and
// refusing it is better than carrying it.
const (
	maxTiers     = 64
	maxRuleTypes = 32
	maxOutcomes  = 32
)

// MaxDelta bounds one award's delta, whether the caller computed it or an outcome declared
// it. A match is worth tens or hundreds of points; a delta near this is a unit error or an
// extra digit, and it is refused rather than stored.
const MaxDelta = 1_000_000

// maxPoints bounds start_points, floor and ceiling. Points live in a 32-bit column; this
// leaves room for a delta on top of the largest ceiling.
const maxPoints = 1_000_000_000

// defaultRuleType is the battle rule type a player has points in before a game publishes
// its own list.
const defaultRuleType = "ranked"

// keyPattern is the shape of a tier key and a rule type: a lower-case slug, the same
// vocabulary lobby setting keys use (internal/rules).
var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Tier is one step of the ladder: the points at which it begins, and the key a player is
// shown.
type Tier struct {
	Key       string `json:"key"`
	MinPoints int    `json:"min_points"`
	// Floor makes the tier a protected step: once a player holds points in it or above it, no
	// award takes them below its min_points. A game whose players keep a tier once they reach it
	// (and whatever that tier unlocks) marks it; a ladder without any behaves as before.
	Floor bool `json:"floor,omitempty"`
}

// Policy is how points move in one battle rule type: where a player starts, the band an
// award's result is clamped into, and the named outcomes a caller may report instead of a
// delta. Ceiling is nil for no ceiling. A Policy returned by Table.Policy is a copy.
type Policy struct {
	StartPoints int
	Floor       int
	Ceiling     *int
	Outcomes    map[string]int
	// OutcomeLimits bounds what an outcome can do, by name: an award naming an outcome with a
	// limit moves a player only while they hold fewer points than the limit, and never takes
	// them past it. A casual mode that may lift players to a tier but not beyond it, and cannot
	// touch anyone already above it, is one limit on each of its outcomes.
	OutcomeLimits map[string]int
	// TierOutcomes replaces an outcome's delta for players in a tier: tier key, then outcome
	// name. What it leaves out keeps the delta in Outcomes.
	TierOutcomes map[string]map[string]int
}

// OutcomeDelta is what outcome is worth to a player in tier, and whether the policy declares it.
func (p Policy) OutcomeDelta(tier, outcome string) (int, bool) {
	d, ok := p.Outcomes[outcome]
	if !ok {
		return 0, false
	}
	if t, ok := p.TierOutcomes[tier][outcome]; ok {
		return t, true
	}
	return d, true
}

// Limit returns the limit declared for outcome, if any.
func (p Policy) Limit(outcome string) (int, bool) {
	l, ok := p.OutcomeLimits[outcome]
	return l, ok
}

// Clamp returns points limited to [Floor, Ceiling].
func (p Policy) Clamp(points int) int {
	points = max(points, p.Floor)
	if p.Ceiling != nil {
		points = min(points, *p.Ceiling)
	}
	return points
}

// clone returns p sharing nothing with the original.
func (p Policy) clone() Policy {
	out := p
	if p.Ceiling != nil {
		c := *p.Ceiling
		out.Ceiling = &c
	}
	out.Outcomes = maps.Clone(p.Outcomes)
	out.OutcomeLimits = maps.Clone(p.OutcomeLimits)
	out.TierOutcomes = cloneTierOutcomes(p.TierOutcomes)
	return out
}

func cloneTierOutcomes(in map[string]map[string]int) map[string]map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]map[string]int, len(in))
	for tier, outcomes := range in {
		out[tier] = maps.Clone(outcomes)
	}
	return out
}

// policyFields are the keys that exist at the top of the document and again, optionally, in
// each entry of rules. A pointer or nil map is "not stated".
type policyFields struct {
	StartPoints *int           `json:"start_points"`
	Floor       *int           `json:"floor"`
	Ceiling     *int           `json:"ceiling"`
	Outcomes    map[string]int `json:"outcomes"`
	// OutcomeLimits is stated per outcome name; see Policy.OutcomeLimits.
	OutcomeLimits map[string]int `json:"outcome_limits"`
	// TierOutcomes is stated per tier key and outcome name; see Policy.TierOutcomes.
	TierOutcomes map[string]map[string]int `json:"tier_outcomes"`
}

// overlay returns base with every key f states replacing the base's, wholesale: an outcomes
// map in f is the outcomes, not merged into the base's.
func (f policyFields) overlay(base Policy) Policy {
	out := base.clone()
	if f.StartPoints != nil {
		out.StartPoints = *f.StartPoints
	}
	if f.Floor != nil {
		out.Floor = *f.Floor
	}
	if f.Ceiling != nil {
		c := *f.Ceiling
		out.Ceiling = &c
	}
	if f.Outcomes != nil {
		out.Outcomes = maps.Clone(f.Outcomes)
	}
	if f.OutcomeLimits != nil {
		out.OutcomeLimits = maps.Clone(f.OutcomeLimits)
	}
	if f.TierOutcomes != nil {
		out.TierOutcomes = cloneTierOutcomes(f.TierOutcomes)
	}
	return out
}

// document is the shape of the Namespace document, before it is checked.
type document struct {
	RuleTypes []string `json:"rule_types"`
	Tiers     []Tier   `json:"tiers"`
	policyFields
	Rules map[string]policyFields `json:"rules"`
}

// Table is the ladder, the rule types and the points policy in force. It never changes
// after Parse or Defaults returns it, so it is safe to share between requests and to hold
// in a Source.
type Table struct {
	tiers     []Tier
	ruleTypes []string
	base      Policy
	// overrides are the rules entries as the document stated them, kept to build each rule
	// type's effective policy.
	overrides map[string]policyFields
}

// Defaults returns the policy in force when no release carries session.rank: one tier at
// zero points and one battle rule type. See the package comment for why the default ladder
// has one step.
func Defaults() *Table {
	return &Table{
		tiers:     []Tier{{Key: "bronze", MinPoints: 0}},
		ruleTypes: []string{defaultRuleType},
	}
}

// effective is the policy of ruleType: the document's top-level policy with that rule
// type's override laid over it.
func (t *Table) effective(ruleType string) Policy {
	p := t.base
	if o, ok := t.overrides[ruleType]; ok {
		p = o.overlay(t.base)
	}
	return p
}

// Policy returns the points policy in force for ruleType as a copy no caller can use to
// change the Table. A rule type the table does not name gets the top-level policy.
func (t *Table) Policy(ruleType string) Policy { return t.effective(ruleType).clone() }

// Parse builds a Table from a session.rank document. A section the document leaves out
// keeps its default, which is the schema's promise for session.rules too; a section it
// gives replaces the default as a whole, so a tier or a rule type the designers removed
// does not survive from the defaults.
//
// A field the document does not define is an error rather than ignored: the document and
// this code disagree about its shape, and guessing which one is right is not this
// function's job.
func Parse(doc []byte) (*Table, error) {
	var d document
	if err := strictDecode(doc, &d); err != nil {
		return nil, fmt.Errorf("document: %w", err)
	}

	t := Defaults()
	if d.RuleTypes != nil {
		t.ruleTypes = d.RuleTypes
	}
	if d.Tiers != nil {
		t.tiers = d.Tiers
	}
	t.base = d.overlay(t.base)
	t.overrides = d.Rules
	if err := t.validate(); err != nil {
		return nil, err
	}
	return t, nil
}

// validate checks every rule the document states, and reports all problems together so a
// release is fixed once rather than one field per publish.
func (t *Table) validate() error {
	var problems []string
	check := func(ok bool, format string, args ...any) {
		if !ok {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}

	check(len(t.tiers) >= 1, "tiers is empty: a player needs a tier to be in")
	check(len(t.tiers) <= maxTiers, "tiers has %d steps, at most %d are allowed", len(t.tiers), maxTiers)
	seen := make(map[string]bool, len(t.tiers))
	for i, tier := range t.tiers {
		check(keyPattern.MatchString(tier.Key),
			"tiers[%d].key %q is not a lower-case slug (a-z, 0-9, _), 1 to 32 characters", i, tier.Key)
		check(tier.MinPoints >= 0, "tiers[%d].min_points is %d, want 0 or more", i, tier.MinPoints)
		check(!seen[tier.Key], "tiers[%d].key %q is used twice", i, tier.Key)
		seen[tier.Key] = true
		if i > 0 {
			check(tier.MinPoints > t.tiers[i-1].MinPoints,
				"tiers[%d].min_points %d does not start after tiers[%d].min_points %d: tiers are lowest first and each starts after the one before it",
				i, tier.MinPoints, i-1, t.tiers[i-1].MinPoints)
		}
	}

	check(len(t.ruleTypes) >= 1, "rule_types is empty: a player needs a battle rule type to have points in")
	check(len(t.ruleTypes) <= maxRuleTypes,
		"rule_types has %d entries, at most %d are allowed", len(t.ruleTypes), maxRuleTypes)
	seenTypes := make(map[string]bool, len(t.ruleTypes))
	for i, ruleType := range t.ruleTypes {
		check(keyPattern.MatchString(ruleType),
			"rule_types[%d] %q is not a lower-case slug (a-z, 0-9, _), 1 to 32 characters", i, ruleType)
		check(!seenTypes[ruleType], "rule_types[%d] %q is listed twice", i, ruleType)
		seenTypes[ruleType] = true
	}

	t.validatePolicy(check)

	if len(problems) > 0 {
		return errors.New("session.rank: " + strings.Join(problems, "; "))
	}
	return nil
}

// validatePolicy checks the top-level policy and each rule type's effective policy,
// including what an override leaves of the whole once laid over the top level. Every
// reachable total has to be in a tier, so the first tier may begin no higher than the floor.
func (t *Table) validatePolicy(check func(ok bool, format string, args ...any)) {
	for _, ruleType := range slices.Sorted(maps.Keys(t.overrides)) {
		check(slices.Contains(t.ruleTypes, ruleType),
			"rules[%q] is not one of rule_types: an override needs a rule type it applies to", ruleType)
	}

	// The top level is checked as "policy"; a rule type that overrides is checked as its
	// own effective policy, so the message names the entry that is wrong.
	scopes := []struct {
		name string
		p    Policy
	}{{"", t.base}}
	for _, ruleType := range t.ruleTypes {
		if _, ok := t.overrides[ruleType]; ok {
			scopes = append(scopes, struct {
				name string
				p    Policy
			}{fmt.Sprintf("rules[%q].", ruleType), t.effective(ruleType)})
		}
	}
	for _, sc := range scopes {
		p, n := sc.p, sc.name
		check(p.StartPoints >= 0 && p.StartPoints <= maxPoints,
			"%sstart_points is %d, want 0 to %d", n, p.StartPoints, maxPoints)
		check(p.Floor >= 0 && p.Floor <= maxPoints, "%sfloor is %d, want 0 to %d", n, p.Floor, maxPoints)
		if p.Ceiling != nil {
			check(*p.Ceiling >= 0 && *p.Ceiling <= maxPoints, "%sceiling is %d, want 0 to %d", n, *p.Ceiling, maxPoints)
			check(p.StartPoints <= *p.Ceiling, "%sstart_points %d is above ceiling %d", n, p.StartPoints, *p.Ceiling)
			check(p.Floor <= *p.Ceiling, "%sfloor %d is above ceiling %d", n, p.Floor, *p.Ceiling)
		}
		check(p.Floor <= p.StartPoints, "%sfloor %d is above start_points %d: a player would start out of bounds",
			n, p.Floor, p.StartPoints)
		if len(t.tiers) > 0 {
			check(t.tiers[0].MinPoints <= p.Floor,
				"%stiers[0].min_points is %d, want %d or less (the floor): every point total has to have a tier",
				n, t.tiers[0].MinPoints, p.Floor)
		}
		check(len(p.Outcomes) <= maxOutcomes, "%soutcomes has %d entries, at most %d are allowed",
			n, len(p.Outcomes), maxOutcomes)
		for _, name := range slices.Sorted(maps.Keys(p.Outcomes)) {
			check(keyPattern.MatchString(name),
				"%soutcomes name %q is not a lower-case slug (a-z, 0-9, _), 1 to 32 characters", n, name)
			delta := p.Outcomes[name]
			check(delta >= -MaxDelta && delta <= MaxDelta,
				"%soutcomes[%q] is %d, want %d to %d", n, name, delta, -MaxDelta, MaxDelta)
		}
		for _, name := range slices.Sorted(maps.Keys(p.OutcomeLimits)) {
			_, declared := p.Outcomes[name]
			check(declared, "%soutcome_limits[%q] names an outcome this policy does not declare", n, name)
			limit := p.OutcomeLimits[name]
			check(limit >= 0 && limit <= maxPoints, "%soutcome_limits[%q] is %d, want 0 to %d", n, name, limit, maxPoints)
		}
		for _, key := range slices.Sorted(maps.Keys(p.TierOutcomes)) {
			check(slices.ContainsFunc(t.tiers, func(tier Tier) bool { return tier.Key == key }),
				"%stier_outcomes[%q] is not one of the tiers", n, key)
			for _, name := range slices.Sorted(maps.Keys(p.TierOutcomes[key])) {
				_, declared := p.Outcomes[name]
				check(declared, "%stier_outcomes[%q][%q] names an outcome this policy does not declare", n, key, name)
				delta := p.TierOutcomes[key][name]
				check(delta >= -MaxDelta && delta <= MaxDelta,
					"%stier_outcomes[%q][%q] is %d, want %d to %d", n, key, name, delta, -MaxDelta, MaxDelta)
			}
		}
	}
}

// ProtectedFloor is the min_points of the highest floor tier at or below points, or 0 when the
// player has reached none: the lowest total an award may leave someone holding points.
func (t *Table) ProtectedFloor(points int) int {
	floor := 0
	for _, tier := range t.tiers {
		if tier.Floor && tier.MinPoints <= points && tier.MinPoints > floor {
			floor = tier.MinPoints
		}
	}
	return floor
}

// Apply is the total an award of delta leaves a player holding points in ruleType: clamped to
// the floor and ceiling, held by any protected tier already reached, and bounded by upTo (an
// outcome limit) when it is not nil.
func (t *Table) Apply(ruleType string, points, delta int, upTo *int) int {
	next := t.effective(ruleType).Clamp(points + delta)
	// A protected tier the player has reached holds them: no award takes them below it.
	next = max(next, min(points, t.ProtectedFloor(points)))
	if upTo != nil {
		if points >= *upTo {
			return points
		}
		next = min(next, *upTo)
	}
	return next
}

// Tiers returns the ladder, lowest first, as a copy no caller can use to change the Table.
func (t *Table) Tiers() []Tier { return slices.Clone(t.tiers) }

// RuleTypes returns the battle rule types the policy names, in the document's order.
func (t *Table) RuleTypes() []string { return slices.Clone(t.ruleTypes) }

// KnowsRuleType reports whether the policy names ruleType. It is what makes a misspelt
// rule type a refused award rather than a row of its own.
func (t *Table) KnowsRuleType(ruleType string) bool { return slices.Contains(t.ruleTypes, ruleType) }

// LowestTier is the tier zero points is in: the first step, and what a player who has never
// been awarded anything has. It is "" only for a Table no constructor built.
func (t *Table) LowestTier() string {
	if len(t.tiers) == 0 {
		return ""
	}
	return t.tiers[0].Key
}

// TierFor returns the key of the tier points falls in: the last step that begins at or
// below it. Zero and any negative total give the first step.
func (t *Table) TierFor(points int) string {
	if len(t.tiers) == 0 {
		return ""
	}
	tier := t.tiers[0].Key
	for _, step := range t.tiers[1:] {
		if points < step.MinPoints {
			break
		}
		tier = step.Key
	}
	return tier
}

// Source hands out the policy in force right now. Handlers call Current on every request
// and never keep the result, so a loader that swaps in a published ladder changes
// behaviour on the next request without any handler knowing where it came from.
type Source interface {
	Current() *Table
}

// Static is a Source that always returns the same table: the compiled-in defaults until the
// loader has read a release, and a pinned ladder in tests.
type Static struct {
	T *Table
}

// Current returns the fixed table, or Defaults when none was given.
func (s Static) Current() *Table {
	if s.T == nil {
		return Defaults()
	}
	return s.T
}

// strictDecode decodes one JSON document into v, refusing fields v does not define and
// anything after the document.
func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after the document")
	}
	return nil
}
