# Key budgets

The proxy can keep a ledger of what each client key uses, in tokens and in dollars at API
list price, and show it at `GET /v1/budgets`. It can also keep part of the logins' weekly
limits for the keys that have a guarantee, and pace the keys that are `limited` so that what
is left lasts until the reset. It is off by default. Counting happens after a call, away
from its path.

```yaml
key-budgets:
  enforce: "off"
  timezone: "America/New_York"
  names-file: "/run/gateway/key-names.json"
  keys:
    - name: app
      mode: free
      guarantee:
        claude: {usd-per-day: 40, usd-per-week: 200}
    - {name: agent, mode: free, subagents-as: swarm}
    - {name: swarm, mode: limited}
    - {name: budget-reader, mode: control}
```

## The block

| Setting | Meaning | Default |
| --- | --- | --- |
| `enforce` | `off` counts only. `when-ready` starts on a provider once its error check has passed, and stays on. `on` starts at once | `when-ready` |
| `timezone` | whose midnight starts "today" | `America/New_York` |
| `names-file` | which key has which name | `/run/gateway/key-names.json` |
| `dashboard-url` | where a login is signed in again, shown to `control` keys. An `https` address without a user, a password or a query | none |
| `cache-read-weight` | the share of a cache read's price that counts toward a login's limits, 0 to 1. It changes nothing in the dollars shown | `1` |
| `hold-margin` | how far off the ledger's dollars may be, as a factor: what is owed is held this many times over, and a block of the error check passes within it | `1.5` |
| `cushion-percent` | percent kept on top of a hold, which only keys with a guarantee may use | `2` |
| `burst-hours` | how many hours of pace the pot of the `limited` keys can save up | `12` |
| `spare` | `open-hours` and `keep-hours`: how many hours of pace the pot must hold for spare capacity to open, and below which it closes (Spare capacity) | `3` and `2` |
| `agent-limits` | what the `control` key may change at most (Changes): `max-hours` for one change, `extra-usd-per-day`, `redemptions-per-day` | `12`, `300`, `1` |
| `prices` | your own prices for a model, in dollars per million tokens, and `web-search` in dollars per search | the shipped list |
| `rates-since` | per provider, when a percent of a login's week changes its worth (A percent that changes its worth) | none |
| `nitro.min-hours-to-reset` | a free reset is redeemed only when the login's own reset is further away than this | `48` |
| `agent-limits.redemptions-per-day` | how many free resets may be redeemed in a day, by all `nitro` keys together. `0` redeems none | `1` |
| `keys` | the keys by name, the most important first | none |

A key's `mode`:

- `free`: no pace. A named key that isn't under `keys` is `free` without a guarantee.
- `limited`: shares one pot per provider with the other `limited` keys (The pace).
- `nitro`: served like `free`, and redeems a free reset when Claude is used up (Free resets).
- `spare`: served only while spare capacity is open, also with `enforce: off`, where it never
  is.
- `control`: gets a `403` with `"code": "control_key"` on every route behind a client key
  but `/v1/budgets` and what is under it, sees every key there, and makes the changes.

The first key must be `free` or `nitro`. No budget rule ever refuses it.

`subagents-as` books the calls of a key's sub-agents on another listed key. A call is a
sub-agent's when Claude Code sends `X-Claude-Code-Agent-Id` with anything but `main`, or
Codex says `thread_spawn` in `X-Codex-Turn-Metadata` or `collab_spawn` in
`X-Openai-Subagent`. On a websocket each turn is looked at again. With
`codex.response-steering` on, turns sent while one runs count on the key of the running one,
and are refused like any call when the key has become `control`. A `control` key can't have
`subagents-as`. A sub-agent that asks `/v1/budgets` is `you` under the key its calls count on.

A `prices` entry replaces the rates it names and leaves the others:

```yaml
  prices:
    some-model: {input: 3, output: 15, cache-read: 0.3, cache-write-5m: 3.75, cache-write-1h: 6}
```

Changes apply on a config reload. A block with a mistake never keeps the proxy from
starting or reloading: the last good block stays, or none at boot, and `problems` says why.

### A percent that changes its worth

When a provider changes what a login's week holds, for example because a promotion ends, what
the logins have taught is wrong from that moment on. Name the moment, with its zone:

```yaml
  rates-since: {claude: 2027-01-04T00:00Z}
```

Until then each login keeps the worth it has learned. For a provider with a start value,
which is Claude, what is held back and the pace already count with the lower worth after
the moment, so they pass it without a jump. A login that is worth less than the start
value counts at what it has now until then.

From then on nothing learned earlier counts, neither for
`usd_per_percent` nor in the error check, a block that was open is dropped, and each login
starts as it would without a history. The check counts from zero, and a provider that
enforces goes on enforcing meanwhile. For Codex, which has no start value, that means no
holds and no pace until one login has used 10 percent. A moment in the past works too: what
the logins taught after it stays. What it drops doesn't come back when the setting goes,
or is moved to an earlier moment: only a later one counts again.
`providers[].rates_since` shows it. A gateway from before this setting refuses the whole
block, so take it out before you go back to one.

A change nobody named shows by itself with the second bad block after it, as
`error_check.rate_jump` and as an event of kind `rate_jump`. Nothing else changes: the logins
learn the new worth block by block. To drop what they learned before, set `rates-since` to its
`since`. Steady use of the logins outside the gateway looks the same. A worth that falls to
under a third shows only as `outside_use`. When the logins are on different plans, read
`from_usd` and `to_usd` as a ratio: they are a mean of the two. A second change that comes
before the logins have learned the first isn't told.

### Child keys

A listed key with `may-have-children: true` can give a part of its work a key of its own, with
a cap in dollars. Not a `control` key, and not `other`.

```yaml
    - {name: agent, mode: free, may-have-children: true}
```

Whoever holds the parent's key makes the child's: `sk-t3c-` and 32 random hex digits. The
gateway is only told its SHA-256, and never stores or logs the key.

```
PUT /v1/budgets/keys/<id>        with the parent's key
{"key_sha256": "<64 hex digits>", "label": "a thread", "cap_usd": 25, "expires_at": "2027-01-31T00:00:00Z", "ended": false}
-> {"id": "<id>", "used_usd": 0}
```

- The id is 1 to 128 letters, digits, `-` or `_`. Send it again, with every field, to change
  the label, the cap or the expiry, to end the key, or to open an ended one before it expires.
- `cap_usd: null` is no cap, `0` refuses every call. A cap below what is used is taken.
- `403`: the key may not have children, or is a child itself. `404`: the id is another key's
  child. `409`: the id has another key, or the key another id. `503`: it couldn't be stored,
  send it again.

`GET /v1/budgets/keys?after=<cursor>` lists the calling key's children with their use since
`counting_since`: `used_usd` at API list price, `calls`, `tokens`, `unpriced_models` and
`refused`. With the `next` of an earlier answer it gives only those that changed since. Without
one, or with one the gateway doesn't know, as after a restart, it gives all that haven't expired.
`parent.used_usd_today` is what counts on the parent's own name today, so without what
`subagents-as` books elsewhere.

A call with a child key is its parent's call to everything else here: the mode, the pace, the
holds, `subagents-as`, the ledger and the usage history. Besides that it counts on the child. It
reads nothing of its parent's budget: `/v1/budgets` and all that is under it refuse it. A child
key anywhere in a request decides it, whatever other key is beside it, a Realtime client secret
too. Two different child keys in one request are `child_key_unknown`.

| `code` | Status | When |
| --- | --- | --- |
| `child_key_spent` | 429 | what is used and the calls under way reach the cap |
| `child_key_ended` | 401 | it was ended, or has expired |
| `child_key_unknown` | 401 | the gateway doesn't know it, or its parent may no longer have children |
| `child_key_not_allowed` | 403 | on `/v1/budgets` and what is under it, for a new Realtime client secret, and on `/v1/tunnel` and `/v1/ws` |

`child_key_spent` says what the child has used, not its cap: "Thread budget: this thread is
stopped after $12.00. It goes on when its budget is raised or its due date is moved". A client
can stop a child at a due date by setting its cap to what is used. When only the calls under way
take up the rest, it says both amounts, and that it goes on when they are done.

On an open websocket each turn is asked anew. A Realtime connection or call is asked after each
response, and ends with the refusal once its child may not go on.

They hold with `enforce: off` too, count nowhere as a refusal of the parent's, and write no error
log. While the stored child keys can't be read, their calls get a `503` and `problems` says
`child_keys_not_loaded`.

An expired key stays known as ended for 35 days, counted from its last `PUT` when that is
later. When the store is lost, send the same `PUT` again: the key works as before, and its
use starts at 0 with a new `counting_since`.

A gateway from before this setting refuses the whole block, so set `may-have-children` after the
update, and take it out before you go back to one.

### The names file

```json
{"version": 1, "names": {"<sha256 of the key, lowercase hex>": "app"}}
```

It holds no key, only hashes. It is read at the start and again within 10 seconds of a
change. A key that isn't in it counts as `other`. When the file can't be read at the start,
every call counts as `other` and is served, whatever the budgets say. When it breaks later,
the last names stay. Both are in `problems`.

## Who is served

Nothing in this section applies with `enforce: off`, on a provider that doesn't enforce yet,
or to token counting, but one thing: `spare` keys are refused there. A login whose levels are over an hour old, or whose
dollars per percent aren't known, has no hold and counts for no pace.

A guarantee is dollars at API list price on one provider, per day and per week. What is
still owed of it until a login's reset is held on the login whose week resets last, among
those without a free reset, and what doesn't fit goes to the next. The last day's part
shrinks to nothing by the reset. When the logins can't hold all guarantees, they are filled
in the order of `keys`, and `problems` says `guarantees_over_pool`.

Usage runs out in this order:

1. `spare` keys.
2. `limited` keys, when their pot is empty and they are past their guarantee.
3. Every key without a guarantee, on a login that is down to its hold and the cushion.
4. Keys with a guarantee, the last listed first. One stops only at what the keys listed
   above it are still owed, past its own guarantee too.

A hold takes the place of the flat reserve of [model routing](model-routing.md) on its
provider. When the usage history or the block can't be read, keys are served as if there were
no budgets. So is every call while no key names could be read. While the ledger can't be read,
the budgets hold on what was used since the start: the pot goes on from what it held before,
and a hold counts no earlier use as spent.

### The pace

A provider's pace is what its logins have left, less the holds, their cushion and what was
kept back, plus 100% for each free reset that can still be used, over the hours to each
login's reset. It fills the pot, up to `burst-hours` of it. The calls of `limited` keys come
out of it, those still running included, with cache reads at `cache-read-weight`. Once
empty, the pot opens again at an hour's worth of pace, or at a twelfth of the time left
until the reset when that is less.

### Free resets

When a `nitro` key is refused because every enabled Claude login is used up, the proxy
redeems one free reset in the background. That call still fails, and its retry gets through.
A redeemed reset can't be undone, so all of this has to hold:

- The levels of every enabled Claude login are under an hour old. One that can't be read
  blocks redemptions until it is read again or disabled.
- A fresh read of each of them shows none that can serve again, and the one to redeem at 95%
  or more of its week, with a free reset left.
- The login's own reset is more than `nitro.min-hours-to-reset` away, or the free reset
  expires before it.
- The day's `redemptions-per-day` aren't used up, and the login wasn't tried today. The day
  is the one of `timezone`.

The attempt is saved before the request leaves and is never repeated, whatever the answer.
When there was none, the next reading of the levels says whether it worked. After a look
that redeems nothing, the next one comes 10 minutes later at the earliest.

A login that was refilled before its reset, by the proxy or by hand, loses its cooldown and
its last quota reading, so it serves again at once.

### Spare capacity

What the `limited` keys leave unused goes to the `spare` keys. Spare capacity opens on a
provider when its pot holds `spare.open-hours` of pace and a login could serve a key without
a guarantee. It closes when:

- the pot is down to `spare.keep-hours` of pace: `used`, or `swarm_back` when the `limited`
  keys used more than an hour's pace in the last hour
- no login could serve such a key for 10 minutes: `used`
- the pot wasn't known for 10 minutes: `stale`

While the pot isn't known, `spare` keys are refused at once.

## Changes

`POST /v1/budgets/changes`, with a `control` key. Any other key gets a `403` `not_manager`.

```json
{"id": "1", "op": "mode", "key": "swarm", "mode": "nitro", "minutes": 180, "reason": "...", "thread": "..."}
{"id": "2", "op": "limits", "state": "off", "minutes": 360, "reason": "...", "thread": "..."}
{"id": "3", "op": "extra", "usd": 100, "minutes": 240, "reason": "...", "thread": "..."}
```

- `mode`: a `limited` key takes `limited`, `spare` or `nitro`, a `spare` key `spare` or
  `off`. Both take `default`, which ends the change. No other key can be changed.
- `limits`: `off` serves the `limited` keys with an empty pot too. `on` ends that.
- `extra`: dollars for the `limited` keys once their pot is empty.
- What they spend beyond the pot because of a change counts toward
  `agent-limits.extra-usd-per-day`. At that amount the changes that allow it end by
  themselves. It counts again from midnight in `timezone`.
- `id` is yours. The same `id` again gets the first answer and changes nothing.
- A change past a bound is refused whole, with the bound in the answer.
- Changes and the day's sums survive a restart. A change that can't be stored gets a `503`
  `not_ready` and isn't made. So does one while the store doesn't answer a read within 2 seconds.
- A client key of `access.api-keys`, another key with a vendor's prefix or an email address in
  `reason` or `thread` is stored as `[key]` or `[email]`. An `id` that holds one is refused.

With `enforce: off` nothing a change does reaches a `limited` key.

## The refusal

A refused call reaches no login and no upstream, sets no cooldown and isn't retried. A route
goes on to its next provider first. The answer is a `429`, with `Retry-After` (61 seconds or
more), `x-should-retry: false` and, in `error`:

| Field | |
| --- | --- |
| `code` | `gateway_key_budget` |
| `key` | the key's name |
| `reason` | `pace`, `hold` or `spare` |
| `retry_at` | when to try again |
| `message` | `Gateway budget: key swarm has used its pace. Opens 15:39Z. This is not your thread's own budget. (reset after 30m0s)` |

`error.type` is `rate_limit_error`. On `/v1/responses`, its `compact` and
`/backend-api/codex/*` it is `usage_limit_reached`, with `resets_at` and `resets_in_seconds`,
which Codex shows as a used-up limit. A responses websocket gets it as an error frame, never
on the upgrade.

With `codex.response-steering`, every turn on an open connection is asked for, too. When only
that connection's login is held, the connection closes, and the client's next one gets
another login.

When every login is used up, a key inside its guarantee gets the provider's own error.

## The endpoint

`GET /v1/budgets`, with any client key but a child key. A key sees its own line. A `control` key
sees every key and every login, with the login's email masked. Without the block the answer is
`{"version":1,"enabled":false}`.

- `keys[].today` and `keys[].week`: calls, tokens by class and dollars, since midnight and
  over the last seven days. Both go by the hour, so the week can be up to an hour longer.
- `keys[].by_provider`: the same dollars by provider.
- `unpriced_models`: models used this week with no price. They are charged as the dearest
  model of their provider.
- `keys[].guarantee`: per provider, what a day guarantees, what is left of it today, what is
  held and what the logins fall short of.
- `keys[].refused`: today's refusals by reason. `empty` counts the calls that
  found every login used up.
- `keys[].last_refused`: the latest refusal of each provider and model in the last hour,
  newest first and at most 50. `model` is the name the client asked for, `reason` is `pace`,
  `hold` or `spare` when the budget refused the call, and `empty` when it failed because every
  login of the provider has used up its limit. `retry_at` is when it opens again. A call that
  a route served elsewhere isn't in it. It is empty after a restart. With `enforce: off` only
  `spare` keys are refused by the budget, and `empty` is listed for every key.
- `providers[].enforcing`, `pace_usd_per_hour`, and `pot` with its dollars, its most, when it
  opens again (`opens_at`) and since when it has been under two hours of pace (`low_since`).
- `providers[].week`, for every key: what the provider's logins have left of their week, as one
  pool. It says nothing of what a key may still use, so a key can be refused with 30% left.
  - `logins`: the enabled logins that can serve. One that needs a new sign-in or is held by
    its provider doesn't count. Only Claude, Codex and Antigravity logins have limits the
    gateway reads, so for any other provider this is 0.
  - `read`: how many of those have a weekly level that is at most an hour old and whose reset
    hasn't passed.
  - `left_percent`: the average over the logins that were read, `null` when none was.
  - `next_reset_at`: the earliest weekly reset among them.
  - `used_up_until`: when the first login has room again, by its week and its 5-hour limit. It
    is only set when every login that counts was read and none has room.
  - Antigravity goes by its limits for Gemini. They are only shown: no budget goes by them.
- `providers[].logins[]`: `held_percent` and `cushion_percent`. `redeem_blocked` says why a
  Claude login's free reset can't be redeemed: `no_organization_id` when its file lacks the
  id, `unread` when its levels can't be read. `null` when nothing is in the way.
- `providers[].logins[].sign_in_needed_since`: since when the gateway has given up on the login
  until somebody signs in again. A restart keeps the time. `null` when no sign-in is needed,
  also for a login that is switched off by hand or used up.
- `providers[].logins[].provider_hold`: the provider has blocked the account, which a new
  sign-in doesn't fix. `reason` is `account_on_hold` or `terms`, with `since`. `null` otherwise.
- `dashboard_url`, for a `control` key: the block's `dashboard-url`, `null` when it isn't set.
- `levels_read_at`: the oldest last reading among the enabled logins that report a limit
  for the whole login. `levels_stale` is true when it is over an hour old.
- `providers[].logins[]`, for a `control` key: the week's `used_percent`, the free resets, and
  `usd_per_percent`, what one percent of the login's week is worth. It is learned over seven
  days, or from the last two blocks when those are older, from the ledger's dollars and the
  login's own meter, in blocks of 10 percent. Until a login has a block of its own, it goes by
  the provider's other logins, so on a smaller plan it holds too little until then. When none
  has one, Claude goes by $28 and Codex is `null`.
- `providers[].error_check`: of the last 10 blocks of 10 percent, how many the ledger's
  dollars predicted within `hold-margin`. 9 of them have to pass. `failing_since` is set once
  that can't happen any more, so with the second bad one. `rate_jump` is set when a check that
  had passed fails, and its last two bad blocks are off in the same direction by about the same
  factor: a percent's worth went from `from_usd` to `to_usd`, both the average of the two. The
  change lies before `since`, when the second of them closed. Each block is held against what
  its own login has learned since the last change that was told, and counts here only when it is
  off from that too. So a login that meets a told change late can make the check fail while
  `rate_jump` is `null`. A block that shows use elsewhere is no such sign. It stays until the
  check no longer fails.
- `outside_use`: blocks in which the meter moved far more than the ledger explains, so the
  login was used elsewhere. They teach no rate, and count in the check. A login's first block
  is measured against its own average, so steady use elsewhere shows only in the check.
- `providers[].spare`: whether it is `open`, `since` when, when and why it last closed, what is
  left of it (`usd_now`), and what is expected by `expected_until` (`usd_expected`).
- `limits`, `changes` and each key's `mode`, `mode_in_file` and `mode_until`: what is changed
  now. `agent_bounds`: what the day's changes have used.
- `events`: the last 24 hours of the feed.
- `problems`: what is wrong with the ledger, the block, the names, the prices or the child keys.
- `null` means not known, never 0.

The levels, rates and check come from the [usage history](usage-history.md) and need it on.

`calls` counts the proxy's usage records, not the client's requests. Each upstream attempt
is one, so a retry adds one, and so does the use an image tool reports by itself. A failed
attempt counts as a call, with the tokens it reported.

Dollars are what the tokens would cost at API list price. They are not a bill.

`GET /v1/budgets/events?after=<cursor>&limit=<1 to 500>` is the feed of the last 35 days,
oldest first: changes made, ended and refused, calls of a key with a guarantee that were
refused, free resets redeemed, and a percent whose worth jumped (`rate_jump`). `next` is the
cursor for the next call. A `control` key sees every event, another key its own.

`GET /v1/budgets/forecast?hours=<1 to 168>` says per provider what `spare` keys can use now
and in the next hours, when spare capacity opens, what the `limited` keys may use, and which
free resets expire.

## Prices

`internal/keybudget/prices.json` holds OpenRouter's public list, with the higher rates some
models have for long prompts. To refresh it:

```bash
go run ./cmd/fetch_model_prices
```

It needs no key. Dollars are worked out from the stored tokens, so new prices count for the
past as well. Prices that depend on the time of day are left out.

## Storage

Sums per hour, key, provider, login, model, prompt size and service tier, for 35 days, in
the proxy's KV store (`server.kv-store`) under `kb:v1:`. A login is stored by its index,
never by its email. The pots, the day's refusals, the changes and the feed are kept there
too, and each child key by its hash, with its use. A change and a child key are written
before they are answered, spare's opening before it counts, an event before it is shown, and
a redemption before its request leaves: nothing is redeemed when that fails. The rest is
written every 10 seconds and at shutdown, after the last usage records are in, so a crash
loses up to 10 seconds of it. After restoring the store from a backup, the day's count of
redemptions can be one short. When the store is off or can't be read, counting goes on in
memory, `problems` says so, and calls aren't affected. In Home mode the ledger is off, and
no call is refused.

## Switching a login on or off

Use the dashboard, or `PATCH /v8/management/credentials/status`. Don't edit a login's file by
hand while the gateway runs: it can save its own copy over your edit.
