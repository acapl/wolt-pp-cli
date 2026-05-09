---
name: pp-wolt
description: "Wolt's full city-wide discovery feed in your terminal — browse, filter, sort, search, and track venues across... Trigger phrases: `what's open on Wolt`, `Wolt restaurants in Belgrade`, `fastest delivery on Wolt`, `track my Wolt favorites`, `Wolt cities in Serbia`, `use wolt`, `run wolt`."
author: "Alex Plavljanic"
license: "Apache-2.0"
argument-hint: "<command> [args] | install cli|mcp"
allowed-tools: "Read Bash"
metadata:
  openclaw:
    requires:
      bins:
        - wolt-pp-cli
    install:
      - kind: go
        bins: [wolt-pp-cli]
        module: github.com/acapl/wolt-pp-cli/cmd/wolt-pp-cli
---

# Wolt — Printing Press CLI

## Prerequisites: Install the CLI

This skill drives the `wolt-pp-cli` binary. **You must verify the CLI is installed before invoking any command from this skill.** If it is missing, install it first:

1. Install via the Printing Press installer:
   ```bash
   npx -y @mvanhorn/printing-press install wolt --cli-only
   ```
2. Verify: `wolt-pp-cli --version`
3. Ensure `$GOPATH/bin` (or `$HOME/go/bin`) is on `$PATH`.

If the `npx` install fails (no Node, offline, etc.), fall back to a direct Go install (requires Go 1.26.3 or newer):

```bash
go install github.com/acapl/wolt-pp-cli/cmd/wolt-pp-cli@latest
```

If `--version` reports "command not found" after install, the install step did not put the binary on `$PATH`. Do not proceed with skill commands until verification succeeds.

Wolt's consumer API exposes every venue in every city with full metadata (delivery time, rating, distance, cuisine, badges) but no CLI fully exploits it. This one syncs the discovery feed locally, lets you fuse filters and sorts in a single shot (`now --max-delivery 25 --min-rating 9.0 --category pizza`), tracks favorites against a 7-day baseline (`track status`), surfaces the daily turnover (`changes --since yesterday`), and emits stable JSON for agents (`agent brief --json`).

## When to Use This CLI

Use this CLI for any agent task that involves browsing, filtering, sorting, tracking, or comparing Wolt venues across cities. It is read-only and offline-first: every query runs against a locally synced snapshot, so you can pipe `--json` into agents without burning rate limit. Ordering, payment, and account features are out of scope (those require Wolt's authenticated app).

## When Not to Use This CLI

Do not activate this CLI for requests that require creating, updating, deleting, publishing, commenting, upvoting, inviting, ordering, sending messages, booking, purchasing, or changing remote state. This printed CLI exposes read-only commands for inspection, export, sync, and analysis.

## Unique Capabilities

These capabilities aren't available in any other tool for this API.

### Local state that compounds
- **`track`** — Persist a list of favorite venues and check their current online status next to a 7-day median delivery time so you know if 'currently 45 min' is normal or unusual.

  _Use when the user has favorite venues whose drift over time matters — order quality often correlates with delivery-time stability._

  ```bash
  wolt-pp-cli track add 'Roll Sushi'; wolt-pp-cli track status --agent
  ```
- **`changes`** — Show which venues came online or went offline since a prior snapshot and which had material delivery-time changes.

  _Reach for this when the user wants to surface today's openings and closures across the chain — useful for daily ordering decisions._

  ```bash
  wolt-pp-cli changes --city belgrade --since yesterday --agent
  ```
- **`drift`** — For one venue, show median and p90 delivery time, online-rate per day, and an ASCII sparkline of the last N days.

  _Use when the user notices 'this place got slow' and wants to know if it's a real trend or one bad night._

  ```bash
  wolt-pp-cli drift 'Thai Indochine' --days 14 --agent
  ```
- **`worth-it`** — Show only venues whose current delivery time is close to their 7-day median, filtering out spurious 'too good to be true' outliers about to balloon.

  _Use when the user wants the fastest-acceptable option AND wants confidence that the listed time is realistic._

  ```bash
  wolt-pp-cli worth-it --city belgrade --max-delivery 30 --agent
  ```
- **`quietest-time`** — For one venue, returns the hour-of-day with the historically lowest median delivery time over the last 14 days.

  _Helpful when the user is flexible on timing and wants the hour the venue is fastest._

  ```bash
  wolt-pp-cli quietest-time 'Pizza Bar' --agent
  ```

### Discovery that the website cannot do
- **`rare`** — List cuisines or venues that fewer than N venues in the city carry today.

  _Reach for this when the user wants to discover niche cuisines that the homepage's popular-cuisine grid hides._

  ```bash
  wolt-pp-cli rare --city belgrade --max-venues 3 --agent
  ```
- **`presence`** — Find a venue or chain across every synced city; great for asking 'where in Serbia is McDonald's available right now?'

  _Use when the user is planning across multiple cities (catering, travel) and needs to know which Wolt markets carry a chain._

  ```bash
  wolt-pp-cli presence "McDonald's" --country RS --agent
  ```

### Agent-native plumbing
- **`agent brief`** — One stable JSON object with the top-10 venues by blended rating-and-speed score, current open count, snapshot age, and three stochastic-mix picks — designed for LLM ingestion.

  _Use when an agent needs the city's discovery state in one read for downstream reasoning ('what should I order tonight?')._

  ```bash
  wolt-pp-cli agent brief --city belgrade --json
  ```

## Command Reference

**cities** — Wolt's global city directory (975 cities)

- `wolt-pp-cli cities` — List every Wolt city globally

**pages** — Discovery pages: full city feed and curated front-page

- `wolt-pp-cli pages front` — Curated front-page (categories + featured shelves) by lat/lon
- `wolt-pp-cli pages restaurants` — Full city discovery feed (1818 venues for Belgrade) by lat/lon


**Hand-written commands**

- `wolt-pp-cli sync` — Sync a city: fetch /v1/pages/restaurants for the lat/lon and persist a snapshot of every venue
- `wolt-pp-cli now` — Fused live filter+sort: --max-delivery, --min-rating, --category, --badge, --max-distance, --sort (T1 transcendence)
- `wolt-pp-cli ls` — Alias of `now` for venue listing — also accepts --query for substring filter
- `wolt-pp-cli track` — Favorites tracker: track add/remove/list/status with 7-day median delivery baseline (T2 transcendence)
- `wolt-pp-cli changes` — Daily snapshot diff: appeared/disappeared online, delivery-time delta (T3 transcendence)
- `wolt-pp-cli drift` — Per-venue trajectory: median + p90 delivery time, online-rate per day, ASCII sparkline (T4 transcendence)
- `wolt-pp-cli rare` — Cuisines or venues that only N venues in the city carry today (T5 transcendence)
- `wolt-pp-cli presence` — Cross-city venue lookup: find a chain across every synced Wolt city (T6 transcendence)
- `wolt-pp-cli agent` — Agent brief — `agent brief --city <slug> --json` for top-N + open count + mix picks (T7 transcendence)
- `wolt-pp-cli worth-it` — Filter to venues whose live delivery_estimate is within 10% of their 7-day median (T8 transcendence)
- `wolt-pp-cli quietest-time` — Hour-of-day with historically lowest median delivery time for one venue (T9 transcendence)
- `wolt-pp-cli cities list` — Browse the global 975-city directory; --country filter; FTS search by name
- `wolt-pp-cli categories` — Per-city cuisine categories (Belgrade has 24)
- `wolt-pp-cli venues show <slug>` — Single venue view: current online status + 7-day baseline
- `wolt-pp-cli pick` — Random venue suggester (--technique mix/rating/delivery_time/random) — absorbed from what-to-eat
- `wolt-pp-cli search <term>` — FTS5 across synced venues with Serbian Latin-fold (Pistaći, Šumsko voće)
- `wolt-pp-cli sql <select-statement>` — Read-only SELECT against the local SQLite snapshot store
- `wolt-pp-cli doctor` — Self-check: consumer-api reachability, SQLite writability, snapshot freshness


### Finding the right command

When you know what you want to do but not which command does it, ask the CLI directly:

```bash
wolt-pp-cli which "<capability in your own words>"
```

`which` resolves a natural-language capability query to the best matching command from this CLI's curated feature index. Exit code `0` means at least one match; exit code `2` means no confident match — fall back to `--help` or use a narrower query.

## Recipes


### Tonight's fastest-acceptable picks in Belgrade

```bash
wolt-pp-cli now --city belgrade --max-delivery 25 --min-rating 9.0 --agent --select title,venue.address,sortables
```

Live filter+sort over the latest snapshot, projecting only the fields an agent needs.

### Track and check favorites

```bash
wolt-pp-cli track add 'Roll Sushi'; wolt-pp-cli track add 'Pizza Bar'; wolt-pp-cli track status --agent
```

Persist favorite venues and see current online + 7-day median delivery time at a glance.

### What changed in Belgrade since yesterday

```bash
wolt-pp-cli changes --city belgrade --since yesterday --agent
```

Surface new openings, closures, and venues whose delivery time shifted ≥ 5 minutes.

### Where in Serbia is a chain available

```bash
wolt-pp-cli presence "McDonald's" --country RS --agent
```

FTS across every synced Serbian city; returns the venue per city it appears in.

### Agent brief for an LLM picker

```bash
wolt-pp-cli agent brief --city belgrade --json | jq '.top_picks'
```

One JSON object an agent can ingest to answer 'what should I order tonight?' without running multiple commands.

## Auth Setup

No authentication required.

Run `wolt-pp-cli doctor` to verify setup.

## Agent Mode

Add `--agent` to any command. Expands to: `--json --compact --no-input --no-color --yes`.

- **Pipeable** — JSON on stdout, errors on stderr
- **Filterable** — `--select` keeps a subset of fields. Dotted paths descend into nested structures; arrays traverse element-wise. Critical for keeping context small on verbose APIs:

  ```bash
  wolt-pp-cli cities --agent --select id,name,status
  ```
- **Previewable** — `--dry-run` shows the request without sending
- **Offline-friendly** — sync/search commands can use the local SQLite store when available
- **Non-interactive** — never prompts, every input is a flag
- **Read-only** — do not use this CLI for create, update, delete, publish, comment, upvote, invite, order, send, or other mutating requests

### Response envelope

Commands that read from the local store or the API wrap output in a provenance envelope:

```json
{
  "meta": {"source": "live" | "local", "synced_at": "...", "reason": "..."},
  "results": <data>
}
```

Parse `.results` for data and `.meta.source` to know whether it's live or local. A human-readable `N results (live)` summary is printed to stderr only when stdout is a terminal — piped/agent consumers get pure JSON on stdout.

## Agent Feedback

When you (or the agent) notice something off about this CLI, record it:

```
wolt-pp-cli feedback "the --since flag is inclusive but docs say exclusive"
wolt-pp-cli feedback --stdin < notes.txt
wolt-pp-cli feedback list --json --limit 10
```

Entries are stored locally at `~/.wolt-pp-cli/feedback.jsonl`. They are never POSTed unless `WOLT_FEEDBACK_ENDPOINT` is set AND either `--send` is passed or `WOLT_FEEDBACK_AUTO_SEND=true`. Default behavior is local-only.

Write what *surprised* you, not a bug report. Short, specific, one line: that is the part that compounds.

## Output Delivery

Every command accepts `--deliver <sink>`. The output goes to the named sink in addition to (or instead of) stdout, so agents can route command results without hand-piping. Three sinks are supported:

| Sink | Effect |
|------|--------|
| `stdout` | Default; write to stdout only |
| `file:<path>` | Atomically write output to `<path>` (tmp + rename) |
| `webhook:<url>` | POST the output body to the URL (`application/json` or `application/x-ndjson` when `--compact`) |

Unknown schemes are refused with a structured error naming the supported set. Webhook failures return non-zero and log the URL + HTTP status on stderr.

## Named Profiles

A profile is a saved set of flag values, reused across invocations. Use it when a scheduled agent calls the same command every run with the same configuration - HeyGen's "Beacon" pattern.

```
wolt-pp-cli profile save briefing --json
wolt-pp-cli --profile briefing cities
wolt-pp-cli profile list --json
wolt-pp-cli profile show briefing
wolt-pp-cli profile delete briefing --yes
```

Explicit flags always win over profile values; profile values win over defaults. `agent-context` lists all available profiles under `available_profiles` so introspecting agents discover them at runtime.

## Exit Codes

| Code | Meaning |
|------|---------|
| 0 | Success |
| 2 | Usage error (wrong arguments) |
| 3 | Resource not found |
| 5 | API error (upstream issue) |
| 7 | Rate limited (wait and retry) |
| 10 | Config error |

## Argument Parsing

Parse `$ARGUMENTS`:

1. **Empty, `help`, or `--help`** → show `wolt-pp-cli --help` output
2. **Starts with `install`** → ends with `mcp` → MCP installation; otherwise → see Prerequisites above
3. **Anything else** → Direct Use (execute as CLI command with `--agent`)

## MCP Server Installation

1. Install the MCP server:
   ```bash
   go install github.com/acapl/wolt-pp-cli/cmd/wolt-pp-mcp@latest
   ```
2. Register with Claude Code:
   ```bash
   claude mcp add wolt-pp-mcp -- wolt-pp-mcp
   ```
3. Verify: `claude mcp list`

## Direct Use

1. Check if installed: `which wolt-pp-cli`
   If not found, offer to install (see Prerequisites at the top of this skill).
2. Match the user query to the best command from the Unique Capabilities and Command Reference above.
3. Execute with the `--agent` flag:
   ```bash
   wolt-pp-cli <command> [subcommand] [args] --agent
   ```
4. If ambiguous, drill into subcommand help: `wolt-pp-cli <command> --help`.
