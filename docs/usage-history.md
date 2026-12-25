# Usage history

The proxy can read every login's usage limits on an interval and keep what it read: the
levels, every reset, every limit hit, and every read that failed. It is off by default.

```yaml
observability:
  usage:
    history:
      enabled: true
      interval: "5m"     # 1m to 24h
      dir: ""            # default: usage-history in the auth directory
      max-size-mb: 32    # hard cap, 1 to 1024
```

Changes apply on a config reload, without a restart. A value out of range falls back to
its bound or default, so a typo here never keeps the proxy from starting. Home mode does
not poll: there the logins and their limits belong to the Home server.

## What it reads

Enabled Claude, Codex and Antigravity subscription logins. API keys have no usage limits
and are skipped.

When a login served a request since the last poll, the limits in that response's headers
are used and nothing is sent. Otherwise the proxy asks the provider's usage endpoint.
That is not an inference call, and it goes through the same proxy as the login's other
traffic.

Headers never name a login's free resets, and can leave a limit out: Claude names the
Fable week only in answers of Fable models. So a busy login's endpoint is asked too, at
least every half hour. With an `interval` above that, it is asked in every poll.

| Provider | Usage endpoint |
| --- | --- |
| Claude | `GET api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1` |
| Codex | `GET chatgpt.com/backend-api/wham/usage` |
| Antigravity | `POST v1internal:retrieveUserQuotaSummary` |

Claude's query adds the free resets and leaves out the spend. Its request names Claude
Code as the client, since the endpoint answers 429 to any other.

A failed read is recorded as a gap, never as 0%. That login then waits: one interval,
then twice as long after each further failure up to an hour, or longer when the provider
sends `Retry-After`. The other logins are not affected. A read that a stop or a reload
cuts off is no gap.

Polling feeds one thing to [model routing](model-routing.md#free-resets): which logins
have a free reset left. Those are used to zero, the others keep a reserve. It changes
nothing else in routing, and no cooldown or header the proxy keeps. It only reads free
resets and never redeems one.

After every poll the levels of each subscription login, a disabled one too, go to the key
budgets, with the email masked (`a…@example.com`). Budgets and routing get what was read
also while the log can't be written, and nothing once polling is off. Both have to take it
without waiting, because a reload waits for them.

The budgets also get each login's `free_resets`, 0 included, for as long as the last read
of the endpoint says it. A failed read takes it back, and so does an hour without one.

The budgets learn from these levels what a percent of a login is worth in dollars. That
needs readings less than an hour apart: with an `interval` of an hour or more they learn
nothing, and no provider passes the error check.

**Antigravity credits**: with `oauth.providers.antigravity.antigravity-credits` on, any
authenticated Antigravity request refreshes the login's credits hint when that is due. A
usage read is such a request, so it can cause one more upstream call, as an inference
request would. The executor also refreshes the login's token for it when that is due.

## The log

JSON lines in `usage-history-<log ID>-<first seq>.jsonl` files. One proxy process per
directory. Before a write could pass `max-size-mb`, the oldest file is deleted. An
unfinished last write, after a crash, is cut off at the next start.

Every record has `seq` (rising by one), `at`, `kind`, `login` (the account's email, or its
`auth_index` without one), `provider` and `auth`. No record holds a token, key, URL or
answer text.

| Kind | Fields |
| --- | --- |
| `reading` | `observed_at`, `source` (`response-headers` or `usage-endpoint`), and `windows`: each `name`, `used_percent`, `resets_at` when known, `limited` when the provider refuses requests. From the usage endpoint also `free_resets` and `free_resets_until` |
| `reset` | `window`, `reset`, `from_percent`, `to_percent`, `was_resets_at`, `resets_at` |
| `limit` | `window`, `to_percent`, `resets_at` |
| `gap` | `reason` (such as `http_429`, `timeout`, `network`), `failures` in a row, `retry_at` |

A window is named by its length, `5h` or `7d`, with a narrower limit's scope after a
colon: `7d:fable`, `5h:gemini`. A window the provider did not report is absent.

`free_resets` is how many resets the login can redeem by hand right now to refill its
week. Claude: the resets left in grants that clear `seven_day` and are usable, not paused
and not expired, 0 when the login is not eligible. A grant that clears only other windows
is not counted. Codex: its `available_count`. It is absent when the answer did not say, as
in records from before the field existed. `free_resets_until` is the latest expiry among
those counted, absent when one of them never expires or none is left. Codex gives no
expiry.

`reset` is one of:

- `scheduled`: the window's reset time passed, or is under 2 minutes away since clocks
  differ, and a new window began
- `early`: the reset time was still ahead, and the level fell 3 points or more, or a used
  window got a later reset time. This is what a redeemed free reset looks like. The reset
  time may stay the same
- `unknown`: the level fell 3 points or more and the old reset time was not known

A smaller fall is the provider recounting. A window nobody has used has not begun: its
reset time moves until the first use, and that is no reset.

Each event is recorded once, also across restarts, in the poll that first shows it: up to
one interval late.

Headers can be late: a response that was open across a reset still shows the level before
it. When headers contradict the last reading, or are clearly above it within 6 hours of a
reset, they are kept with `unconfirmed: true` and the usage endpoint is asked. Such a
reading sets no level. If the endpoint does not answer, the event waits for the next good
read. One event needs no endpoint: headers that refuse a request (`limited`) in the window
we know are a limit hit, also when the endpoint still says 99%. Soon after a reset, the
endpoint has to agree.

## Reading it

`GET /v8/management/observability/usage/history`, with the management key.

| Parameter | Meaning |
| --- | --- |
| `since`, `until` | RFC 3339 times. `until` is exclusive |
| `login` | an email or `auth_index` |
| `kind` | `reading`, `gap`, `reset`, `limit`. Repeat it or separate with commas |
| `after` | only records with a higher `seq` |
| `limit` | records per page, 1 to 5000, default 1000 |

```json
{
  "enabled": true, "interval_seconds": 300, "log": "9f2c41d07ab3",
  "records": [], "next": 1042, "last_seq": 1042, "truncated": false,
  "bytes": 734003, "max_bytes": 33554432
}
```

Records come oldest first. When `truncated` is true, ask again with `after` set to `next`.
To copy the log, keep `log` and `next` between runs. Start over at 0 when `log` changes or
`last_seq` is lower than your `next`, as after a restored volume.

While it is off, the answer is `"enabled": false` with no records.
