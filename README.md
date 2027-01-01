# downbeat

The command line for [Downbeat](https://downbeat.sh), the monitor for
scheduled jobs. One binary that:

- **wraps a job** (`downbeat run -- COMMAND`) and reports its start, exit
  code, run time and the tail of its output;
- **manages checks** through the Downbeat API (`downbeat checks ...`);
- **serves Downbeat to AI agents** over the Model Context Protocol
  (`downbeat mcp`), so an agent can do what the API can do, and report its
  own long runs.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/downbeat-hq/cli/main/install.sh | sh
```

Or download an archive for your platform (Linux, macOS, Windows, FreeBSD)
from [Releases](https://github.com/downbeat-hq/cli/releases) and check it
against `SHA256SUMS`.

## Set up

Make an API key in Downbeat under **Settings → Service accounts** and put it
in the environment:

```sh
export DOWNBEAT_API_KEY=dbk_...
downbeat whoami
```

| Variable | Purpose |
| --- | --- |
| `DOWNBEAT_API_KEY` | API key of a service account. Reading needs a viewer key, changing checks an editor key. |
| `DOWNBEAT_URL` | Downbeat address, default `https://app.downbeat.sh`. |
| `DOWNBEAT_CHECK` | Default check (name or id) for `run` and `ping`. |
| `DOWNBEAT_PING_URL` | Default ping URL for `run` and `ping`. Needs no API key. |

## Wrap a job

```sh
downbeat run --check "nightly backup" -- /usr/local/bin/backup.sh --full
```

`run` sends a start ping, runs the command with its own stdin, stdout and
stderr, then sends the exit code with the last 10 KB of output. Downbeat
measures the run time between the two and alerts when the job fails, runs
longer than the check's maximum run time, or does not run at all.
`downbeat` exits with the command's exit status.

The job always runs, even when Downbeat cannot be reached: pings are
retried for a while, and if they still fail a warning goes to stderr. Each
ping has an id of its own, so Downbeat counts it once however often it was
sent, and a report that had to wait says for how long.

In a crontab, a ping URL needs no API key:

```cron
0 3 * * * DOWNBEAT_PING_URL=https://ping.downbeat.sh/ping/KEY downbeat run -- /usr/local/bin/backup.sh
```

| Flag | |
| --- | --- |
| `--check NAME` | the check, by name or id (needs `DOWNBEAT_API_KEY`) |
| `--ping-url URL` | the check's ping URL instead |
| `--timeout 2h` | stop the command after this long and report failure |
| `--rid ID` | run id for both pings (default random); shown with them, but overlapping runs of a check are not kept apart |
| `--heartbeat 5m` | send a log ping this often while the command runs (`0`: none) |
| `--metric rows:1200` | a number to report with the finish ping; repeat for more |
| `--no-start` | no start ping, so no run time |
| `--no-output` | send none of the output to Downbeat |

A check with a heartbeat goes down as "stalled" when a run sends no ping
for that long. With `--check`, `run` sends a log ping every half of the
check's heartbeat by itself; with `--ping-url`, give `--heartbeat`.

Metrics are checked against the check's assertions (for example rows > 0)
when the run succeeds. The job can write its own, one `name:number` a
line, to the file named by `$DOWNBEAT_METRICS`:

```sh
downbeat run --check import -- sh -c './import.sh && echo "rows:$(wc -l < done.csv)" >> "$DOWNBEAT_METRICS"'
```

A job can also report them with `downbeat ping 0
--metric rows:1200`.

SIGTERM and SIGHUP are passed on to the command. A command that cannot be
started is reported as exit code 127 (126 when not executable), like a
shell does.

To send pings yourself:

```sh
downbeat ping start --check "nightly backup" --rid "$RUN"
./backup.sh; downbeat ping $? --check "nightly backup" --rid "$RUN"
dmesg | tail | downbeat ping log --check "nightly backup" -m -
```

## Manage checks

```sh
downbeat checks list
downbeat checks create --name "nightly backup" --cron "0 3 * * *" --tz Europe/Berlin --grace 10m --max-runtime 1h --email ops@example.com
downbeat checks create --name "queue worker" --every 5m
downbeat checks create --name "agent: migrate" --every 1d --heartbeat 10m
downbeat checks get "nightly backup"          # includes the ping URL
downbeat checks update "nightly backup" --grace 30m
downbeat checks pause "nightly backup"
downbeat checks resume "nightly backup"
downbeat checks pings "nightly backup" --limit 50
downbeat checks events "nightly backup"
downbeat checks output "nightly backup"       # the newest run's captured output
downbeat checks delete "nightly backup" --yes
```

Checks are named by exact name or by id. Add `--json` for output a script
can read. Durations are written `90s`, `10m`, `2h` or `1d`. Accept values of
`status`, `kind` and `reason` you do not know: Downbeat can add some.

A new check is watched at once. If no run is reported by its next deadline
(the first expected run plus the grace period), it goes down and alerts.

A check that is down stays down until a run succeeds; `checks get` shows
when a run in progress started. When a success broke an assertion,
`checks pings` shows which one and the value, such as
`rows > 1000, got 412`.

Pausing a check that is down ends the outage: `checks events` shows it as
muted, which means no alert was sent. After `checks resume`, a check whose
last run succeeded is `up`; any other is `new` until its next success.
Resuming fails while the check's Kubernetes CronJob is suspended or your
plan has no room for the check.

## Use it from an AI agent (MCP)

There are two ways to connect an agent, with the same tools:

- **The hosted server**, `https://app.downbeat.sh/mcp`. Nothing to install:
  you sign in, or the agent uses an API key. Choose this one for most agents.
  It also works for those on the web, such as Claude and ChatGPT.
- **`downbeat mcp`**, on your own machine, with an API key. Choose it when your
  agent can only start local programs, or when it reports its own runs over an
  unreliable connection: `downbeat mcp` tries to send a report up to four
  times.

### The hosted server

In Claude Code:

```sh
claude mcp add --transport http downbeat https://app.downbeat.sh/mcp
claude mcp login downbeat
```

A Downbeat page opens in your browser, where you choose the account and the
role. The agent never gets more than your own role, and you can disconnect it
under **Settings → Connected agents**.

Claude on the web, ChatGPT, Codex and VS Code on the desktop can sign in too.
Any other agent, and one that runs without a person, uses an API key.
[Connect an AI agent](https://app.downbeat.sh/docs/api#agents) has the steps
for each of them, and the limits, such as 120 tool calls a minute.

### On your own machine

`downbeat mcp` speaks MCP over stdin and stdout. Add it to your agent's
MCP settings, for example in Claude Code:

```sh
claude mcp add downbeat --env DOWNBEAT_API_KEY=dbk_... -- downbeat mcp
```

or in a JSON MCP configuration:

```json
{
  "mcpServers": {
    "downbeat": {
      "command": "downbeat",
      "args": ["mcp"],
      "env": { "DOWNBEAT_API_KEY": "dbk_..." }
    }
  }
}
```

### What an agent can do

**Give an agent the editor role.** It can then look after checks, channels,
maintenance windows and status pages. The admin role also lets it invite
people, change their roles and make API keys, so give it only on purpose. No
agent can change billing or how you sign in.

There is a tool for everything the
[API](https://app.downbeat.sh/docs/api) offers, except the sync that only the
Kubernetes agent sends. By area:

| Area | Tools |
| --- | --- |
| `checks` | the tools in the next table |
| `channels` | `list_channels`, `get_channel`, `create_channel`, `update_channel`, `delete_channel`, `test_channel`, `connect_telegram`, `list_alert_emails`, `update_alert_email` |
| `maintenance` | `list_maintenance_windows`, `get_maintenance_window`, `create_maintenance_window`, `update_maintenance_window`, `end_maintenance_window`, `delete_maintenance_window` |
| `status-pages` | `list_status_pages`, `get_status_page`, `create_status_page`, `update_status_page`, `delete_status_page` |
| `kubernetes` | `list_clusters`, `get_cluster`, `delete_cluster`, `forget_agent` |
| `people` | `list_members`, `get_member`, `update_member`, `remove_member`, `list_invites`, `create_invite`, `resend_invite`, `cancel_invite` (all but `list_members` and `get_member` need the admin role) |
| `service-accounts` | `list_service_accounts`, `get_service_account`, `create_service_account`, `update_service_account`, `delete_service_account`, `create_key`, `revoke_key` (admin role) |
| `billing` | `get_billing`: to read only. A person changes the plan, in the web app |
| `account` | `whoami`, `update_account`, `list_audit_log` (admin role for the last two) |

`downbeat mcp --only checks,channels` offers only the tools of those areas,
and `whoami`, so an agent need not carry them all. Maintenance windows and
status pages take check ids, so offer `checks` with them.

A tool that deletes, removes or revokes needs `confirm_name`, the exact name,
title or email of what goes, and tells the agent to ask you first. The secret
of a new API key or webhook channel is in the answer that makes it, and never
again.

The tools for checks:

| Tool | Does |
| --- | --- |
| `list_checks` | checks with status, filter by status or name; down checks first |
| `get_check` | one check in full |
| `list_pings`, `list_events` | a check's recent pings, and when it went down or up |
| `get_output` | what a run sent: the captured output, to see why it failed |
| `create_check`, `update_check` | make or change a check |
| `pause_check`, `resume_check` | stop or start watching a check |
| `preview_next_runs` | the next runs of a schedule, before a check has it |
| `send_test_ping` | send a check a test ping: it shows in the list and changes nothing else |
| `delete_check` | delete a check; the agent must repeat its exact name |
| `report_run` | ping a check: `start` returns a run id; `success`, `fail` or `exit_code` with that id finishes the run, with optional `metrics`; `log` stores a message and counts as a heartbeat |

An agent can report its own long task: create an interval check once,
call `report_run` with `start` before the work and with `success` or `fail`
after it, and Downbeat alerts you if the agent fails or never finishes, or
if no run comes within the interval and grace period.

`downbeat mcp --read-only` offers only the tools that read, and goes with
`--only`. With a viewer key, Downbeat itself refuses every change.

## Build from source

Needs Go (the version in `go.mod`).

```sh
go build ./cmd/downbeat
go test ./...
```

## Releases

Raising the version in `VERSION` and merging to `main` publishes release
`vX.Y.Z` with archives for every platform (see
`.github/workflows/release.yml`).

## License

Apache 2.0, see [LICENSE](LICENSE).
