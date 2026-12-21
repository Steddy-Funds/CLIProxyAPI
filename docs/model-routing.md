# Quota-aware model routing

Model routing is off by default. It runs in the proxy for requests that match an
explicit route. A route can keep the same model on a different provider or, when
you list fallbacks, switch to another model. The serving model in the upstream
response is preserved.

## Configuration

Add a top-level `model-routing` block to the proxy configuration. The
[disabled example](../examples/model-routing/config.yaml) includes three complete
chains. It contains no credentials. Use served IDs from your proxy's `/v1/models`
list and set `enabled` to `true` to activate the routes. Reloading the configuration
updates subsequent requests.

```yaml
model-routing:
  enabled: false
  low-quota-percent: 10
  recover-quota-percent: 15
  routes:
    - model: gemini-4-neon
      providers: []
      fallbacks:
        - model: gpt-6.3-astra
        - model: claude-opus-5-5
          providers: [claude]
```

The first matching route wins. Matching ignores case and a trailing thinking
suffix. A request for `gemini-4-neon(high)` carries `(high)` to every step.
Fallbacks are ordered, literal model IDs. A fallback does not expand another
route's chain. For example, a route ending in `gemini-3.8-flash-tiered` stops
there even when that model has a separate route to `claude-sonnet-5-5`.
A variant such as `claude-opus-5-5-high` needs its own entry.

Same-model provider changes keep the client's alias for payload rules and usage
reporting. After a model change, the fallback ID takes its place so rules for
the original model do not change the fallback payload.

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

The proxy reads passive snapshots from upstream responses. No quota polling or
additional API request is needed.

| Provider | Signals used |
| --- | --- |
| Codex | `x-codex-primary-*` and `x-codex-secondary-*` usage percentages, Unix reset times or reset delays from observation time. An active window with `x-codex-limit-reached: true` has 0% remaining. |
| Claude | `anthropic-ratelimit-unified-5h-utilization` and `anthropic-ratelimit-unified-7d-utilization` as fractions, with the corresponding Unix `-reset` headers. |
| All other eligible providers | Exhaustion only, through scheduler cooldowns and pre-output quota rejections such as HTTP 429. |

The most used active window determines the remaining percentage for each
credential. Usage above 100% counts as 0% remaining. Expired windows and
model-specific additional limits are ignored.
At or below `low-quota-percent` a credential is set aside. It returns when
remaining quota rises **above** `recover-quota-percent`. Between the thresholds
it keeps its previous state. Missing or expired data clears the low state.
Both percentages are clamped to 0–100. The recovery threshold is raised to the
low threshold if necessary.

The first pass skips low credentials. If no step succeeds and the errors allow
fallback, the proxy revisits providers where it set aside at least one low
credential, in the same order. This includes providers whose other logins were
tried and failed. Scheduler cooldowns still apply. Unknown quota alone never
excludes a credential.

## Request boundaries

A switch can follow a pre-output quota rejection, HTTP 429, or lack of a usable
login. Other client errors, server errors, transport failures, cancellation, and
terminal stop or continuity decisions do not trigger model routing. Once a
stream has returned output, it is never replayed. A successful switch logs the
requested model, serving model and provider, and reason.

Unmatched requests, pinned logins, credential-bound continuations, forced
providers, plugin routing decisions, Home mode, image, speech, decisions, and
token counting use their existing execution paths. SDK clients can opt an
individual request out with `auth.WithModelRoutingExempt`. Handlers supply
`auth.WithModelRouteProviderResolver` to apply entry-protocol rules. Without
that resolver the SDK uses the registry and omits `gemini-interactions` for
fallback targets.

To turn off model routing, set `model-routing.enabled` to `false` or remove the
block and reload the configuration.
