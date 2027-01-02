# Kick-Flight's documents

Everything Kick-Flight reads from otomo, as files. The server publishes these; nothing is typed into the admin site.

| Folder | Contents | Schemas |
|---|---|---|
| `namespaces/` | economy, shop, draws, missions, ranks, loadout, chat, replays | `schemas/` |
| `documents/` | `kf.bot_ai_profiles`, the bots | `documents-schemas/` |
| `masters/` | the 66 game tables, `{"rows": [...]}` each | `masters-schemas/` |

A file is named after its namespace. `kf/deploy/publish.sh` publishes all of it as one release on the channel `live`; how to use it
is in [the runbook](../RUNBOOK.md#changing-things-later).

**`masters/` and `documents/` are a reference copy, not the live balance.** They are what the test server ran on 28 December 2026, with
live tuning from 4 November. On the live server, `publish.sh` reads the tables and bots from the running game instead, and uses
these files only to know which tables must exist.

A release holds exactly the documents it names. `kf/tools/publish_namespaces.py` carries every document already on the channel
forward, so publishing one file does not drop the others.

## Badges

Kick-Flight's badges are tenant data built from otomo's generic mechanisms; the adapter evaluates
no badge rule. `economy.tasks` declares the facts the adapter reports (`battle.result`,
`login.day`, `item.upgraded`, `like.received`, `registration.completed`) and one lifetime track
per rule family (`badge.*`); `economy.rules` declares an `honor:<id>` item per badge (with
`display_slot: honor`) and a `badge.<id>` reward class that grants it; `session.rules` declares the
`honor` display slot. The `badge.*` tracks, `badge.*` classes and `honor:*` items are generated:

    python3 kf/tools/gen_badges.py --catalog <adapter>/config/badge_rule_catalog.json \
        --honors <adapter>/config/masters_honor.json --docs kf/tenant/namespaces [--check]

Do not edit those members by hand; change the catalog and regenerate. The mapping and the list of
what is not ported is `docs/OTOMO_BADGES.md` in the Kick-Flight repository.

## Battle rewards

`match.reward.win` and `match.reward.loss` are what a battle pays. The adapter posts `<class>.premium` for a Flight Pass
holder: the same experience and 1.5 times the Disc Force ("50% Disc Force earnings multiplier in all battles"). Change a
base amount and its premium one together. The grant's key is the base class and the battle entry, whichever class pays.

## Flight Pass daily missions

`mission.daily.premium.play`, `.win` and `.kill` are ordinary daily tracks here: economy has no pass gate. The adapter
decides who sees and claims them (`EconomyMissions.Served`); a change of target or reward changes its table too.

## Capsule policy

When a battle earns a capsule, which kind and how many discs, how long it waits and who may skip the wait are
`economy.rules`, not adapter code:

- `entitlements.capsule` is the kind: at most 6 open (the game's six slots with the Flight Pass, which every account has), the classes it may pay, and a `delay` window of
  10 minutes to 6 hours around the real timers.
- `entitlement_triggers[0]` makes one capsule per verified battle and draws which: wooden with 1 or 2 discs (30 each), standard with
  2 (30), golden with 4 or 5 (5 each).
- A class is a type and its disc count: `match.capsule.<type>[.<discs>]` pays that many `capsule_<type>` tokens, one per
  draw. The adapter reads the type from the class name and rolls as many draws as tokens were paid.
- `early_claim` is the price of opening early: 1 Jet Coin per 90 seconds left. The app works out the price it shows by itself, at
  1 per 200 seconds, so it shows less than is charged.
- `festival` is the type a festival pays (`match.capsule.festival.1` to `.5`, 1 to 5 discs). No trigger mints it: the
  adapter does, once per player per event, when the results open. Its pool `capsule.festival` holds the event's featured
  discs. Change the pool's entries for every event, and `featured_discs` in the adapter's `festival_settings.json` with it.

## Level-up reward

`level.up` is paid once for every player level reached. The client reads the reward it shows from the adapter's
`PlayerLevelUpReward` master (`DemoSessionApi.LevelUp.cs`), so a change here needs the same change there.

## Loadout

A player's decks, the gear on each costume and the active deck are session's Loadout, not `ext`.
`namespaces/session.loadout.json` is the rules document (`active_version` 1, `ready_policy` `free`, no
`lifetime_seconds` because decks are a standing build) with schema version `"1"`: a closed object of
`schema_version` (1), `decks`, `costume_gears` and `active_deck`. `active_deck` must be a key of `decks`;
that is written as sixteen `if`/`then` rules over the bounded range 1 to 16. The player writes it with their
own token (`PUT /api/player/session/loadout`, `If-Match`). `ext.session.player` keeps only `pending_gear`, the
roll the server decided and the player has not yet equipped or discarded.
