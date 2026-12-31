# Quota-aware model routing

Model routing is off by default. It runs in the proxy for requests that match an
explicit route. A route can keep the same model on a different provider or, when
you list fallbacks, switch to another model. The serving model in the upstream
response is preserved.

## Configuration

Add a top-level `model-routing` block to the proxy configuration. The
[disabled example](../examples/model-routing/config.yaml) shows how to combine
provider selection with model fallbacks. It contains no credentials. Use IDs
from your proxy's `/v1/models` list and set `enabled` to `true` to activate
the routes. Reloading the configuration updates subsequent requests.

```yaml
model-routing:
  enabled: false
  low-quota-percent: 10
  recover-quota-percent: 15
  reset-soon-hours: 5
  routes:
    - model: gemini-4-neon
      providers: []
      fallbacks:
        - model: gpt-6.3-astra
        - model: claude-opus-5-5
          providers: [claude]
      except-keys: [agents]
```

The first matching route wins. Matching ignores case and a trailing thinking
suffix. A request for `gemini-4-neon(high)` carries `(high)` to every step.
Fallbacks are ordered, literal model IDs. A fallback does not expand another
route's chain. For example, a route ending in `gemini-3.8-flash-tiered` stops
there even when that model has a separate route to `claude-sonnet-5-5`.
The example covers both `gemini-4-neon` and `gemini-4-neon-xhigh` because
clients may send either the alias or the upstream ID. It also lists the
Antigravity variants `claude-opus-5-5-high` and `claude-sonnet-5-5-high`
explicitly. These are distinct model IDs. Each follows its plain Claude
counterpart and is eligible only on Antigravity.

For example, a direct request for `gpt-6.3-astra` tries Codex first and then
any other provider advertising that exact ID. If the only available provider
is Codex, the route stays on Codex. A request for Neon that falls back to
Astra can continue to Opus because Neon lists Opus as its next fallback.

Same-model provider changes keep the client's alias for payload rules and usage
reporting. After a model change, the fallback ID takes its place so rules for
the original model do not change the fallback payload.

After a model change, an output limit above what the fallback can write is
lowered to the fallback's own limit, in every client format. For example, a Neon
request with `maxOutputTokens: 262144` reaches Opus with `max_tokens: 128000`
instead of a 400. A smaller or missing limit stays as the client sent it. So does
a limit for a model the client asked for directly, and for a fallback whose own
limit the gateway doesn't know.

## Keys without fallbacks

`except-keys` on a route lists client keys by their names in the
[`key-budgets`](key-budgets.md) block. For a call of such a key the route has no
fallbacks: it tries the route's own model on its `providers`, and nothing after it. When
that model can't serve, because its logins are used up, signed out, switched off or
withheld by a budget, the client gets that reason.

The name is the one the call counts on, so a sub-agent is known by its key's
`subagents-as` name. On a websocket each turn goes by its own name. `other` stands for every
key without a name. A call that has no name at all, as without a `key-budgets` block, keeps
the fallbacks.

## Provider order

For each model, the proxy tries providers that serve that exact ID and support
the entry protocol. An explicit `providers` list restricts the set and sets its
order. With an omitted or empty list, native providers come first in the order
below, followed by all other registered providers sorted by name.

| Model prefix | Native providers |
| --- | --- |
| `gemini-` | `gemini`, `vertex`, `gemini-cli`, `aistudio` |
| `gpt-`, `codex-`, or `o` followed by a digit | `codex` |
| `claude-` | `claude` |

For example, if only two compatible providers advertise a GPT ID, both are
eligible even if Codex is absent. Grok models are excluded as sources and
destinations. The `xai` provider is excluded from both discovery and provider
lists.

Each provider uses the usual credential scheduler, including its priority,
affinity, retry limits, and cooldown checks. It tries eligible logins before
moving on. The proxy exhausts same-model options before trying the first
configured model change. It skips positive cooldown waits while a later step
remains.

## Quota and recovery

The proxy uses response headers and the model catalogs it already fetches.
Routing adds no quota polling or extra upstream requests. Which logins have a
[free reset](#free-resets) left comes from the [usage history](usage-history.md)
poller, when that is on.

| Provider | Signals used |
| --- | --- |
| Codex | `x-codex-primary-*` and `x-codex-secondary-*` usage percentages, Unix reset times or reset delays from observation time. With `x-codex-limit-reached: true`, the fullest window has 0% remaining until its reset. |
| Claude | `anthropic-ratelimit-unified-5h-utilization` and `anthropic-ratelimit-unified-7d-utilization` as fractions, with the corresponding Unix `-reset` headers. |
| Antigravity | `models.<id>.quotaInfo` from the credential's `fetchAvailableModels` catalog. Remaining quota is `remainingFraction` × 100%. A valid `resetTime` alone means 0% remaining. |
| All other eligible providers | Exhaustion only, through scheduler cooldowns and pre-output quota rejections such as HTTP 429. |

For Codex and Claude, any active window that runs low sets the whole credential
aside. Usage above 100% and a Claude window with `-status: rejected` count as 0%
remaining. Expired windows and model-specific additional limits are ignored.

Antigravity tracks each upstream model ID separately on each credential.
Low quota on `gemini-4-neon-xhigh` leaves `gemini-3.8-flash-tiered` and Claude
models on that login available. The lookup resolves aliases and uses the
catalog's default variant for a bare family such as `gemini-4-neon`. A suffix
such as `(low)` selects the corresponding variant when available. A thinking
level supplied only in the request body can make the executor choose a
different variant.

Antigravity quota updates with successful catalog fetches. The normal refresh
interval is three hours. Failed probes back off, and lazy mode refreshes on
demand. Quota is held in memory only. Restoring a catalog at startup leaves
quota unknown until a fresh fetch. Missing or invalid entries, windows whose
`resetTime` has passed, and observations older than six hours are unknown.

At or below `low-quota-percent` (default 10), the proxy sets the credential aside
for the affected models. It returns when remaining quota rises **above**
`recover-quota-percent` (default 15). Between the thresholds it keeps its previous
state. Missing or expired data clears the low state.
Both percentages are clamped to 0–100. The recovery threshold is raised to the
low threshold if necessary.

A window that resets within `reset-soon-hours` (default 5) is not held back: what
is left of it would be lost at the reset, so it may be used to zero. `0` keeps the
reserve until the reset, and the setting is clamped to 0–168. The normal mark
stays when the reset time is unknown. A window with nothing left or refused by
the provider stays set aside, and so does a login in a scheduler cooldown.

Each window is judged on its own. A 5-hour window is always within 5 hours of its
reset, so at the default it is used up freely, but it never lifts the reserve of
a week that is days from its own reset. A week keeps its reserve until its last
5 hours.

### Free resets

A free reset is one the account's owner can redeem by hand to refill its week.
A login that has one left keeps nothing back: it is set aside only once a window
has 0% remaining, whatever the two percentages say, and returns above 0%. A login
without one keeps the normal reserve. Each login is judged by its own free resets.
The proxy never redeems one.

The usage history poller reads them from the Claude and Codex usage endpoints at
least every half hour (or every `interval`, when that is longer). A login keeps the
normal reserve while its free resets are not known:

- usage history is off, or the login has not been read yet
- its last read failed, or the answer did not say
- its last read is more than an hour old. With an `interval` above one hour, a
  free reset counts only for the first hour after each read
- the last of the free resets it had has expired since
- its provider has none to read, such as Antigravity

### Key budgets

Where a [`key-budgets`](key-budgets.md) block holds guaranteed capacity on a provider,
that hold replaces the reserve above: no login of the provider is set aside for being
low. With `enforce: off`, without a `key-budgets` block, or on usage levels over an hour
old, the reserve applies as described.

A step whose logins are all withheld from the client key is passed over like one
without logins. When no step serves the request, the answer is the budget's own
refusal with the earliest time a step opens. A quota error that a provider sent
goes before it.

### Passes

The first pass skips low credentials. If no step succeeds and the errors allow
fallback, the proxy revisits providers where it set aside at least one low
credential, in the same order. This includes providers whose other logins were
tried and failed. Scheduler cooldowns still apply. Unknown quota alone never
excludes a credential.

## Request boundaries

A switch can follow a pre-output quota rejection, HTTP 429, or lack of a usable
login. Other client errors, server errors, transport failures, cancellation, and
terminal stop or continuity decisions do not trigger model routing. Once a
stream has returned output, it is never replayed. A non-quota error during
stream startup also ends the routed request, so the handler cannot restart
the chain on an error such as a 403 or 503. A successful switch logs the
requested model, serving model and provider, and reason.

Unmatched requests, pinned logins, continuations bound to a login of any of the
request's providers, forced providers, plugin routing decisions, Home mode, image,
speech, decisions, and token counting use their existing execution paths. SDK clients
can opt an individual request out with `auth.WithModelRoutingExempt`. Handlers supply
`auth.WithModelRouteProviderResolver` to apply entry-protocol rules. Without
that resolver the SDK uses the registry and omits `gemini-interactions` for
fallback targets.

To turn off model routing, set `model-routing.enabled` to `false` or remove the
block and reload the configuration.

## Every login switched off

When no login can serve a call, and each login that otherwise could is switched off in the
dashboard, the error says so and names the providers:

> Gateway: every Claude login is switched off in the gateway's dashboard. Switch one on to
> go on. Signing in again won't help.

Its code is `gateway_logins_off`, with the providers' ids in `provider`. It carries
`x-should-retry: false` and no `Retry-After`. The status is the one the client of each path
stops at:

| Path | Status | `error.type` |
| --- | --- | --- |
| `/v1/messages` | 403 | `permission_error` |
| `/v1/responses`, `/v1/responses/compact`, `/backend-api/codex/*` | 400, on a websocket a frame with it | `invalid_request_error` |
| any other | 503 | `api_error` |

A login that is signed out, cooling down, withheld by a budget or removed keeps the error
it had, and so does a model that no login has, on or off.
