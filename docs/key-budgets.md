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
| `cache-read-weight` | the share of a cache read's price that counts toward a login's limits, 0 to 1. It changes nothing in the dollars shown | `1` |
| `hold-margin` | what is owed is held this many times over, since the dollars in a percent are an estimate | `1.5` |
| `cushion-percent` | percent kept on top of a hold, which only keys with a guarantee may use | `2` |
| `burst-hours` | how many hours of pace the pot of the `limited` keys can save up | `12` |
| `prices` | your own prices for a model, in dollars per million tokens, and `web-search` in dollars per search | the shipped list |
| `nitro.min-hours-to-reset` | a free reset is redeemed only when the login's own reset is further away than this | `48` |
| `agent-limits.redemptions-per-day` | how many free resets may be redeemed in a day, by all `nitro` keys together. `0` redeems none | `1` |
| `keys` | the keys by name, the most important first | none |

`spare` and the rest of `agent-limits` are checked, and don't do anything yet.

A key's `mode`:

- `free`: no pace. A named key that isn't under `keys` is `free` without a guarantee.
- `limited`: shares one pot per provider with the other `limited` keys (The pace).
- `nitro`: served like `free`, and redeems a free reset when Claude is used up (Free resets).
- `spare`: always refused so far, also with `enforce: off`.
- `control`: gets a `403` with `"code": "control_key"` on every route behind a client key
  but `/v1/budgets`, and sees every key there.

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

### The names file

```json
{"version": 1, "names": {"<sha256 of the key, lowercase hex>": "app"}}
```

It holds no key, only hashes. It is read at the start and again within 10 seconds of a
change. A key that isn't in it counts as `other`. When the file can't be read at the start,
every key is `other`. When it breaks later, the last names stay. Both are in `problems`.

## Who is served

Nothing in this section and the next applies with `enforce: off`, on a provider that doesn't
enforce yet, or to token counting. A login whose levels are over an hour old, or whose
dollars per percent aren't known, has no hold and counts for no pace.

A guarantee is dollars at API list price on one provider, per day and per week. What is
still owed of it until a login's reset is held on the login whose week resets last, among
those without a free reset, and what doesn't fit goes to the next. The last day's part
shrinks to nothing by the reset. When the logins can't hold all guarantees, they are filled
in the order of `keys`, and `problems` says `guarantees_over_pool`.

Usage runs out in this order:

1. `spare` keys.
2. `limited` keys, when their pot is empty and they are past their guarantee.
3. Every key without a guarantee, or past it, on a login that is down to its hold and the
   cushion.
4. Keys inside their guarantee, the last listed first. One stops only at what the keys
   listed above it are owed.

A hold takes the place of the flat reserve of [model routing](model-routing.md) on its
provider. When the usage history, the ledger or the block can't be read, keys are served as
if there were no budgets.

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

### The refusal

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

When every login is used up, a key inside its guarantee gets the provider's own error.

## The endpoint

`GET /v1/budgets`, with any client key. A key sees its own line. A `control` key sees every
key and every login, with the login's email masked. Without the block the answer is
`{"version":1,"enabled":false}`.

- `keys[].today` and `keys[].week`: calls, tokens by class and dollars, since midnight and
  over the last seven days. Both go by the hour, so the week can be up to an hour longer.
- `keys[].by_provider`: the same dollars by provider.
- `unpriced_models`: models used this week with no price. They are charged as the dearest
  model of their provider.
- `keys[].guarantee`: per provider, what a day guarantees, what is left of it today, what is
  held and what the logins fall short of.
- `keys[].refused`: today's refusals by reason. `empty` counts the calls inside a guarantee
  that found every login used up.
- `providers[].enforcing`, `pace_usd_per_hour`, and `pot` with its dollars, its most, when it
  opens again (`opens_at`) and since when it has been under two hours of pace (`low_since`).
- `providers[].logins[]`: `held_percent` and `cushion_percent`. `redeem_blocked` says why a
  Claude login's free reset can't be redeemed: `no_organization_id` when its file lacks the
  id, `unread` when its levels can't be read. `null` when nothing is in the way.
- `levels_read_at`: the oldest last reading among the enabled logins that report a limit
  for the whole login. `levels_stale` is true when it is over an hour old.
- `problems`: what is wrong with the ledger, the block, the names or the prices.
- `null` means not computed yet, never 0.

`calls` counts the proxy's usage records, not the client's requests. Each upstream attempt
is one, so a retry adds one, and so does the use an image tool reports by itself. A failed
attempt counts as a call, with the tokens it reported.

Dollars are what the tokens would cost at API list price. They are not a bill.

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
never by its email. The pots and the day's refusals are kept there too. All of it is written
every 10 seconds and at shutdown, after the last usage records are in. A crash loses up to
10 seconds. Redemptions are the exception: each is saved before its request leaves, and
nothing is redeemed when that fails. After restoring the store from a backup, the day's count
of redemptions can be one short. When the store is off or can't be read, counting goes on in memory, `problems`
says so, and calls aren't affected. In Home mode the ledger is off, and no call is refused.
