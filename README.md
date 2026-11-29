# tf

**A prettier, interactive terraform.**

`tf` wraps your existing `terraform` and turns the wall-of-text output of
`plan`, `apply`, and `destroy` into a clean, interactive TUI — live progress
with ETAs, and a collapsible plan tree you can actually read. Everything else
passes straight through.

![demo](demo.gif)

> A personal fork of [jdforsythe/tf](https://github.com/jdforsythe/tf) (MIT),
> with prompts for missing variables, import/move/forget support in the plan
> tree, diffs inside JSON and multi-line strings, the target cloud account
> above the tree, re-planning with `r`, and a few display fixes.

[![ci](https://github.com/Federico-Baldan/tf/actions/workflows/ci.yml/badge.svg)](https://github.com/Federico-Baldan/tf/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/Federico-Baldan/tf)](https://github.com/Federico-Baldan/tf/releases)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

## Why

A `terraform plan` with a few dozen resources scrolls hundreds of lines of
diff past you, and the one line you care about — `Plan: 3 to add, 1 to
change, 2 to destroy` — is buried at the bottom. Applies are worse: long
resource names stream by with no sense of progress.

`tf` reads terraform's machine-readable `-json` UI stream and the structured
plan from `terraform show -json` instead of scraping text, and renders:

- **Live activity view** — during refresh and apply, an active list of
  resources: yellow with a spinner while running, flashing green and
  disappearing when done. Errors stick in red.
- **Progress headline** — percent, progress bar, `done/total`, active count,
  per-resource timing, and a naive ETA from the observed completion rate.
  When no resource has finished or failed for 3 seconds, a highlight sweeps
  the bar right to left, so a slow resource doesn't look frozen. While
  planning, or in an apply that only imports or moves, there is no total
  yet, so a moving track stands in for the bar.
- **Collapsible plan tree** — resources grouped into
  `＋ create / ～ update / ± replace / － destroy` (plus `↓ import`, `→ move`,
  `⊘ forget`, and `▶ invoke` for actions), collapsed to just names by
  default. Expand any resource for an attribute-level diff: `old → new`,
  `(known after apply)`, `(sensitive)`, and `# forces replacement` flags.
  JSON inside a string (IAM policies, `jsonencode`) is diffed key by key,
  and multi-line text (`user_data`, heredocs) line by line. Long values are
  cut so the change stays in view. Long addresses are cut in the middle, so
  the `for_each` or `count` key at the end stays visible.
  Output changes and detected drift get their own sections.
- **Missing variables, asked for** — if a required variable has no value,
  `tf` prompts for it instead of failing, then re-runs the plan. Values go
  to terraform through `TF_VAR_*` (never the process list); strings are taken
  as typed, lists and maps as HCL. Variables declared
  `sensitive = true` (and secret-looking names) are hidden as you type.
- **A real approval gate** — for `apply`/`destroy` the plan tree *is* the
  confirmation prompt. Review, then press `a` `y`. Destroys get a red
  warning with the count.
- **Where it lands** — above the tree, a `target` line per cloud provider:
  AWS profile, account, role and region (SSO profiles, role profiles and
  aws-vault included), Azure subscription, GCP project, OCI profile and
  tenancy. `tf` reads them in the order each provider uses (provider block
  first, then environment variables and config files), offline, and never
  prints a secret. A value set by an expression shows its source instead,
  such as `from var.x`.
- **Re-plan in place** — after editing a `.tf` file during review, press
  `r` `y` to plan again with the same flags and variables.

## Install

```sh
brew install federico-baldan/tap/tf
```

or with Go:

```sh
go install github.com/Federico-Baldan/tf@latest
```

or grab a binary from [releases](https://github.com/Federico-Baldan/tf/releases),
or build from source with `make install`.

`go install` and `make install` need Go 1.27.4 or newer. An older `go`
downloads it itself (`GOTOOLCHAIN=auto`, the default).

`tf` invokes whatever `terraform` is on your `PATH`. Point it elsewhere with
`TF_BIN` — OpenTofu works too: `TF_BIN=tofu tf plan`.

## Use

Use it exactly like terraform:

```sh
tf plan                    # live refresh → collapsible plan tree
tf plan -out=x.tfplan      # same, and keeps the plan file
tf apply                   # plan → review tree as approval gate → live apply
tf apply x.tfplan          # review a saved plan, then apply it
tf apply -auto-approve     # skip the review screen
tf destroy                 # same flow, with a red warning
tf init / state / fmt / …  # passed through untouched
```

When stdout isn't a terminal (CI, pipes, scripts), `tf` execs terraform
directly with your original arguments — no TUI, no `-json`, identical
behavior and exit codes. It's safe to alias: `alias terraform=tf` if you
like to live dangerously, though the whole point is that `tf` is shorter.

### Keys

| Key | Action |
|---|---|
| `↑`/`↓` or `j`/`k` | move |
| `enter` / `space` | expand / collapse resource |
| `e` / `c` | expand / collapse all |
| `pgup`/`pgdn`, `g`/`G` | page, jump to top/bottom |
| `a` then `y` | apply the plan |
| `r` then `y` | re-run the plan (not for a saved plan file) |
| `q` / `esc` | quit (prints the plan summary) |

During a plan or apply, `q` or `ctrl-c` asks terraform to stop gracefully;
pressing it again force-kills.

### Flag handling

`apply` and `destroy` always plan to a file first (the review tree needs it,
and it's how `-json` mode supports approval at all). Plan-shaping flags —
`-var`, `-var-file`, `-target`, `-replace`, `-destroy`, … — are forwarded to
the plan step; `-parallelism` and `-lock*` go to both steps. `-json`,
`-no-color`, and `-input` are managed by the wrapper. Errors exit `1`.

## How it works

```
tf apply
 ├─ terraform plan -json -out=<tmp>   → streamed events drive the activity view
 ├─ terraform show -json <tmp>        → structured diff builds the review tree
 └─ terraform apply -json <tmp>       → streamed events drive the progress view
```

No text scraping, no PTY tricks — just terraform's
[machine-readable UI](https://developer.hashicorp.com/terraform/internals/machine-readable-ui)
and [JSON plan representation](https://developer.hashicorp.com/terraform/internals/json-format).

## Development

```sh
make build            # build ./tf
cd demo && terraform init && ../tf apply    # play with the demo stack
vhs demo.tape         # re-record demo.gif (brew install vhs)
```

The `demo/` stack creates only the builtin `terraform_data` resource, so it
needs no cloud account or credentials. It also declares an empty `aws`
provider for the `target` line, which `terraform init` downloads.

## License

[MIT](LICENSE) — original work © Jeremy Forsythe, modifications © Federico Baldan.
