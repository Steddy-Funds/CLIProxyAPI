# Key budgets

The proxy can keep a ledger of what each client key uses, in tokens and in dollars at API
list price, and show it at `GET /v1/budgets`. It is off by default. Counting happens after
a call, away from its path, and nothing here refuses a call, with one exception: a key in
mode `control` can only read `/v1/budgets`.

```yaml
key-budgets:
  enforce: "off"
  timezone: "America/New_York"
  names-file: "/run/gateway/key-names.json"
  keys:
    - {name: app, mode: free}
    - {name: agent, mode: free, subagents-as: swarm}
    - {name: swarm, mode: limited}
    - {name: budget-reader, mode: control}
```

## The block

| Setting | Meaning | Default |
| --- | --- | --- |
| `timezone` | whose midnight starts "today" | `America/New_York` |
| `names-file` | which key has which name | `/run/gateway/key-names.json` |
| `cache-read-weight` | the share of a cache read's price that counts toward a login's limits, 0 to 1. It changes nothing in the dollars shown | `1` |
| `hold-margin` | how far off the ledger's dollars may be, as a factor, for a block of the error check to pass | `1.5` |
| `prices` | your own prices for a model, in dollars per million tokens, and `web-search` in dollars per search | the shipped list |
| `keys` | the keys by name, the most important first | none |

`enforce`, `guarantee`, `spare`, `nitro`, `cushion-percent`, `burst-hours` and `agent-limits` are checked, and don't do anything yet.

A key's `mode` is `free`, `limited`, `nitro`, `spare` or `control`. The first key must be
`free` or `nitro`. Only `control` does something so far: that key gets a `403` with
`"code": "control_key"` on every route behind a client key but `/v1/budgets`, and sees
every key there. A named key that isn't under `keys` is `free`.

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

## The endpoint

`GET /v1/budgets`, with any client key. A key sees its own line. A `control` key sees every
key and every login, with the login's email masked. Without the block the answer is
`{"version":1,"enabled":false}`.

- `keys[].today` and `keys[].week`: calls, tokens by class and dollars, since midnight and
  over the last seven days. Both go by the hour, so the week can be up to an hour longer.
- `keys[].by_provider`: the same dollars by provider.
- `unpriced_models`: models used this week with no price. They are charged as the dearest
  model of their provider.
- `levels_read_at`: the oldest last reading among the enabled logins that report a limit
  for the whole login. `levels_stale` is true when it is over an hour old.
- `providers[].logins[]`, for a `control` key: the week's `used_percent`, the free resets, and
  `usd_per_percent`, what one percent of the login's week is worth. It is learned over seven
  days from the ledger's dollars and the login's own meter. Claude starts at $15, Codex at
  `null` until its first 10 percent.
- `providers[].error_check`: of the last 10 blocks of 10 percent, how many the ledger's
  dollars predicted within `hold-margin`. 9 of them have to pass.
- `outside_use`: blocks in which the meter moved far more than the ledger explains, so the
  login was used elsewhere. They teach no rate, and count in the check.
- `problems`: what is wrong with the ledger, the block, the names or the prices.
- `null` means not known, never 0.

The levels, rates and check come from the [usage history](usage-history.md) and need it on.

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
never by its email. They are written every 10 seconds and at shutdown, after the last usage
records are in. A crash loses up to 10 seconds. When the store is off or can't be read,
counting goes on in memory, `problems` says so, and calls aren't affected. In Home mode the
ledger is off.
