# ak

Run Claude Code, Codex, Pi and Antigravity side by side. Give each setup a
name and pick it when you launch. One terminal can keep working on a feature
while another reviews the diff with a different model.

```sh
ak work                        # start Claude Code
ak review:high                 # start Codex with high reasoning effort
ak work -p "Explain the diff"  # pass arguments straight to Claude Code
ak                             # choose a command in the terminal
```

![The ak inline launcher showing commands, engines, models and remaining quota, with work selected](docs/launcher.png)

## Install

Download a [release](https://github.com/abcdlsj/ak/releases/latest) for macOS
or Linux, extract `ak` and put it on your `PATH`. Install the engines you use
(`claude`, `codex`, `pi` or `agy`) on the same `PATH`.

If you have Go 1.27.3 or later, you can install from source instead.

```sh
go install github.com/abcdlsj/ak@latest
```

## Set up your first commands

Run `ak`. On first launch, choose **API provider** for an account or custom
endpoint, **Engine login** for an isolated sign-in, or **Pool** to combine
existing providers. Press `n` to add another command later.

You can also set up the two commands above from the shell. This example
uses one Command Code account named `team` for both engines.

```sh
ak login command-code team
ak add work   --account team --kind claude
ak add review --account team --kind codex
ak work
```

Run `ak vendor list` to see other vendors. Depending on the vendor, `ak login`
can reuse an existing sign-in, start a device login or prompt for a key.
You can also [import existing setups](docs/guide.md) with
`ak import --from cc-switch`, `--from pi` or `--from claude-settings`.

## Use the inline launcher

The launcher remembers the last command you used in this directory or a
sibling worktree. Move with `↑` and `↓`, filter with `/` and press `q` to exit.

| View | What to look for | Keys |
| --- | --- | --- |
| `1` Launch | One row per command, with the quota window that has the least left. | `Enter` run, `←` / `→` switch engines, `v` choose a variant, `i` inspect |
| `2` Providers | Compare quota windows and balances. Remote accounts get a row each under `provider/account`. | `Enter` edit the local provider, `r` refresh, `a` sign in |
| `3` Usage | See tokens and estimated cost by command or model, plus Antigravity activity. | `←` / `→` change range, `Enter` show models, `Esc` go back |

Use `ak board` for full-screen charts. Press `Tab` to switch between quota and usage.

### Edit one command or the shared provider

In the example above, select `work` and press `e` (`ak edit work`) to change
its model or endpoint. Press `o` (`ak edit team`) to change the shared
provider's defaults or key. The editor lists the commands that share the
key. Press `Ctrl+S` to save or `Esc` to cancel.

Clear a command's endpoint with `Ctrl+U` to inherit the shared default again. If a relay and the billing service use different
credentials, set the [quota source, base and key](docs/status.md#separate-quota-credentials)
on the shared provider.

## Keep typing `claude` and `codex`

Optionally run `ak install` once for zsh, bash or fish, then open a new
shell. Use `ak use` to choose what the engine commands run here.

```sh
ak use work             # claude in this repository and its worktrees
ak use -g review:high   # codex wherever no local binding applies
ak use                  # show each engine's current target and why
ak use --all            # list bindings and global defaults
ak use --off claude     # remove the local claude binding
ak use -g --off codex   # clear the global codex default
```

For one invocation, `AK=native claude` uses the engine's own settings.
Explicit commands such as `ak work` still work independently of bindings.
For scripts, use `ak run work` or the generated `ak-work` command.
For an editor that uses ACP, `ak acp claude` follows the same local selection.
Use `ak acp --provider work claude` to pin one session.

## Add failover

With two Claude Code commands named `work` and `backup`, create a pool that
tries `work` first and falls back to `backup`.

```sh
ak add writers --kind claude --member work --member backup --strategy order
ak show writers
ak writers
```

In Launch, press `p` to create a pool or `e` to edit a selected pool. Group
members into priority tiers and set quota reserves. Press `i` to inspect
routing. See [Pools](docs/pools.md) for rotation, quota-aware selection and
model mapping.

## Inspect and troubleshoot

| Command | What it does |
| --- | --- |
| `ak list` / `ak accounts` | List commands and the accounts they share. |
| `ak show work` | Inspect the resolved endpoint and model. |
| `ak status work` | Check setup, balance and recent usage without a model request. |
| `ak quota` / `ak usage` | Print remaining quota or usage from session logs. |
| `ak check work` | Send a small live request and measure latency. This can use tokens. |
| `ak models work` | Ask the provider which models it serves. |
| `ak doctor` | Diagnose missing commands, credentials and stale bindings. |

## More

- [Guide](docs/guide.md) covers shell setup, variants, native logins, Pi and ACP.
- [Health, balance and usage](docs/status.md) explains quota plugins and usage accounting.
- [Service deployment](docs/service.md#deploying) covers `ak serve`, routes, tokens
  and the `ghcr.io/abcdlsj/ak` image. See [remote clients](docs/service.md#clients)
  to connect another machine with `ak remote add`.
- [Architecture](docs/architecture.md) explains how vendors, accounts, providers
  and command names fit together.

## Uninstall

Run `ak uninstall` to remove shell integration. If you installed hooks,
run `ak hook uninstall` too. Remove the `ak` binary and generated `ak-*`
commands. Back up `~/.config/ak/` before deleting it if you want to keep
your settings or credentials. If you used Pi, remove the entries generated
by ak from Pi's `models.json`.
