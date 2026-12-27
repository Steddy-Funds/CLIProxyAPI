# CPA fork

`main` mirrors [upstream](https://github.com/router-for-me/CLIProxyAPI).
`akiva/feature-tip` is the release branch for the single server binary.

## Features

| PR | Change | Configuration |
| --- | --- | --- |
| [#1](https://github.com/Steddy-Funds/CLIProxyAPI/pull/1) | Provider selection and quota-based model fallbacks | [Routing guide](docs/model-routing.md) and [disabled example](examples/model-routing/config.yaml) |
| [#2](https://github.com/Steddy-Funds/CLIProxyAPI/pull/2) | Claude Opus and Sonnet 5.6 | Default catalogs, for the Antigravity variants upstream does not list. Request handling is upstream's since v8.1.38. Existing routes stay unchanged. |
| [#3](https://github.com/Steddy-Funds/CLIProxyAPI/pull/3) | Usage history: polls every login's usage limits and keeps levels, resets and limit hits | [Usage history](docs/usage-history.md). Off by default. |
| [#4](https://github.com/Steddy-Funds/CLIProxyAPI/pull/4) | Routing keeps 3% of a window in reserve instead of 10%, and nothing once the window is near its reset | `low-quota-percent`, `recover-quota-percent` and `reset-soon-hours` in the [routing guide](docs/model-routing.md#quota-and-recovery) |
| [#5](https://github.com/Steddy-Funds/CLIProxyAPI/pull/5) | Routing keeps 10% of a window in reserve for a login without a free reset, and nothing for one that has a free reset left. Replaces the 3% of #4 and lowers `reset-soon-hours` to 5 | [Free resets](docs/model-routing.md#free-resets). Needs usage history on. |
| [#14](https://github.com/Steddy-Funds/CLIProxyAPI/pull/14) | Key budgets, release 1: counts what every client key uses in tokens and list dollars, and learns what a percent of each login is worth. Refuses nobody | [Key budgets](docs/key-budgets.md). Off without a `key-budgets` block. Levels and rates need usage history on. |
| [#28](https://github.com/Steddy-Funds/CLIProxyAPI/pull/28) | Key budgets, release 2: guarantees, an even pace, changes by one managing key, spare capacity and nitro. A client is told why no login can serve and until when, and a route goes on past a model whose logins are switched off | [Key budgets](docs/key-budgets.md). `enforce: off` refuses no call but a `spare` key's. The last two need no configuration. |
| [#39](https://github.com/Steddy-Funds/CLIProxyAPI/pull/39) | Key budgets, release 3: holds and pace get ready ahead of time for a percent that changes its worth, and the status says why a provider is out. A route goes on past a login its provider blocked | [Key budgets](docs/key-budgets.md). `rates-since`, `dashboard-url` and `except-keys` are unset by default. Take them out of the config before going back to release 2. |
| [#43](https://github.com/Steddy-Funds/CLIProxyAPI/pull/43) | `/v1/budgets` says for every key what each pool of logins has left of its week, over how many logins, and the next reset. It only informs | [Key budgets](docs/key-budgets.md), `providers[].week`. Nothing to configure |
| [#42](https://github.com/Steddy-Funds/CLIProxyAPI/pull/42) | Antigravity's own `agy`, in its gateway mode, is listed the models this gateway's Antigravity logins offer, with their thinking levels, in one fixed order. Every other client's list stays as it was | Nothing to set. `agy` is told by its User-Agent. |
| [#45](https://github.com/Steddy-Funds/CLIProxyAPI/pull/45), [#46](https://github.com/Steddy-Funds/CLIProxyAPI/pull/46), [#51](https://github.com/Steddy-Funds/CLIProxyAPI/pull/51) | A key with `may-have-children` can give a part of its work a key of its own, with a cap in dollars that also holds with `enforce: off`. A child's call is its parent's in everything else, and what the child is refused never counts on the parent | [Key budgets](docs/key-budgets.md#child-keys), `may-have-children`, `/v1/budgets/keys` |
| [#53](https://github.com/Steddy-Funds/CLIProxyAPI/pull/53) | When every Google login is used up, Codex's paths say so and until when, from the first call on, so Codex stops after one call. The same for a used-up Claude login on the first call | [Key budgets](docs/key-budgets.md). Needs a `key-budgets` block to list it in `last_refused`, the answer itself needs nothing |
| [#56](https://github.com/Steddy-Funds/CLIProxyAPI/pull/56), [#57](https://github.com/Steddy-Funds/CLIProxyAPI/pull/57) | When no login can serve, Antigravity's own `agy`, in its gateway mode, gets a status it stops on, with the same text: 400 when every login needs a new sign-in or is switched off, 429 when all are used up. It retries a 503 for over two minutes. Every other client keeps the 503 | Nothing to set. `agy` is told by its User-Agent, on the `/v1beta` paths. |
| [#60](https://github.com/Steddy-Funds/CLIProxyAPI/pull/60) | A 429 from Antigravity that names neither a used-up quota nor a time pauses that model for 30 seconds at most. The gateway's own pause used to double up to 30 minutes, although Google served again | Nothing to set. With `max-retry-interval: 30` the gateway waits such a pause out and serves the caller. |
| [#62](https://github.com/Steddy-Funds/CLIProxyAPI/pull/62) | When every step of a route is paused for a short time, the call waits for the one that opens first. It used to get a 503 at once, on a route without a fallback too. A signed Antigravity conversation, which may not leave Google, waits as well | Nothing to set. It waits within `request-retry` and `max-retry-interval`. |

## Updating the fork

1. Fetch upstream tags and main. Fast-forward the fork's main to upstream main. Verify the newest stable release tag directly against upstream before merging or deploying.
2. Start independent changes from the current upstream base. Keep one feature per branch. Target this fork's `akiva/feature-tip` with a PR. Note any dependency on earlier fork changes.
3. Bring new upstream releases into the tip with a merge. Resolve integration conflicts on the tip. Keep the feature branches independent.
4. Run the affected package tests, vet and build the server. Merge reviewed, passing PRs with a merge commit so each feature can be reverted individually. Update this table when the feature set changes.
5. Build the gateway with plugin support from the tested tip. Embed the upstream release version and the tip commit in the binary. Smoke-test the image before deployment. Check the running process for both values and verify inference through the client endpoints after rollout.
