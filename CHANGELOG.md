# Changelog

All notable changes to tops are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.5.0] - 2027-01-01

### Added

- `tops -e <env> top [--node N] [--role R] [-w N]`: each role's cgroup on every node, found through its unit's main process: CPU over one second against its weight, memory against `memory.high` and `memory.max`, memory pressure, OOM kills and restarts; and from its metrics port the Go heap against `GOMEMLIMIT` and `GOMAXPROCS`. `-w` reads again every N seconds, in place on a terminal. `--json` prints a `Top` document per read.
- `tops -e <env> logs`: each role's journal on every node, merged by time, each node by its own clock, printed in UTC; `-f` follows until Ctrl-C. `-n` the newest lines of each node, `-t` the last 30m, 2h, 1d; `-g` greps on the node; `-E` errors and worse, `--warn` warnings and worse, `-q` without Temporal's shard and task-queue chatter; `-s` counts lines per level and lists the most frequent messages; `--raw` prints one JSON entry per line. A node that cannot be read is named once the rest is out, exit 5.
- `tops -e <env> audit [-v] [--window 15s]`: every role's metrics port scraped twice, a window apart, and one line per layer a request crosses (frontend, history, matching, persistence, the database pools) against thresholds measured on the lab at 5 and 10 workflows/s. Long polls are left out of the frontend's latency; a counter that went down is a restart, not a negative rate; a layer no role exported is missing, never healthy. The first marked line is where to look. It is a report: exit 0 whatever it finds, 5 when a role could not be read. `--json` prints an `Audit` document with `verdict` and `closest`.
- `tops -e <env> pprof <role> --node N [cpu|heap] [--seconds 30]`: a CPU profile (the default, 1 to 300 s, said on stderr before it starts) or a heap profile of one role on one node, fetched through the SSH connection from the role's loopback pprof port, with no lock and no helper. It is written to a temporary file next to its name and renamed once whole: `./pprof-<node>-<role>-<kind>-<time>.pb.gz`, with the `go tool pprof` command to open it. `--json` prints a `Profile` document.
- `tops -e <env> investigate '<ui-url>'`: the workflow a Temporal UI URL names (its id URL-decoded, a `/` in it included) in one Markdown report, `./investigate-<id>-<time>.md`, also printed: the execution with its shard and history host, the history by event type with its failures and last events, what it waits on, its task queue's pollers and backlog, its visibility row beside the execution, the PostgreSQL sessions of Temporal's role by state and wait event, and every role's log lines on every node that mention it in its time window. A source that cannot be read is a line of its section; a workflow that is not there is `investigate.not_found`, exit 1.
- `tops -e <env> targets [--job temporal]`: the Prometheus file_sd array of the spec, one group per role instance on its metrics port, labelled `job`, `env`, `cluster`, `node` and `role`, sorted by node and role with one group per line, so a file written from it changes only where the spec did. It reads the spec alone: no node, no `secrets.env`.

### Fixed

- The help of `audit`, `drift`, `logs`, `promote`, `restart`, `rollback` and `top` printed its continuation lines indented; a test now walks every command's help for it.

## [0.4.0] - 2026-12-24

### Added

- `tops -e <env> plan` checks the running cluster: fields that cannot change after bootstrap (cluster name, shards, the store), the store's identity by the cluster id it holds, and no release change (that is `upgrade`). Each changed dynamic-config key is classed hot, restart or unknown: a role reloads without a restart only when every changed key is hot.
- `tops -e <env> apply [--node N] [--force] [-y]`: plans again under the lock, shows the plan and asks; then writes the hot changes on every node at once, and restarts the rest one role on one node at a time, history, matching, frontend, worker, each between a gate before and a gate after, stopping at the first that fails. Each node's files are snapshotted first; the summary ends with the rollback command. `--force` passes a failed gate on one `--node`, never with `-y`.
- `tops -e <env> restart <role>|--all [--node N]`: one node at a time between the same gates, under the same lock.
- `tops -e <env> rollback [list]`: every node's history merged by run, newest first, with which runs can be rolled back. `rollback <apply-id>` (a unique prefix will do) restores each node's files from the run's snapshot, rolling as apply does, and is itself a run that can be rolled back.
- `tops -e <env> drift`: files edited or deleted by hand since tops wrote them, units started, stopped, enabled or disabled outside tops, roles running a release other than `current`, and ring members the spec does not name, each with its fix. Exit 0 none, 2 drift, 5 when something could not be read.
- `tops promote <from> <to> [--only versions,namespaces,settings] [--partial] [-y]`: the values proven in one environment written into another's files at the lines they change, comments and order kept; never identity fields or `temporal.version`, which is `upgrade`'s. Keys unknown to the target's Temporal minor are refused unless `--partial` leaves them out; the target is validated after writing and put back if that fails.

## [0.3.0] - 2026-12-12

### Added

- `tops -e <env> bootstrap [-y]`: installs Temporal on fresh nodes and starts every role. Under the cluster lock it reads the sizes, the store and each node, shows the plan and asks (only `y` is yes; `-y` skips the question, and with no terminal or with `--json` it refuses with `refused.no_tty` instead of waiting). Then it stages the releases, sets up or migrates the databases from the first node, validates and writes every node's files, and starts the roles in stages (frontend, history, matching, worker), one node at a time, each waited for until its ring is whole and it is back; last, the spec's namespaces. It ends with what tops leaves to the operator (load balancer, Prometheus targets, a first backup). Exit 0 done, 1 failed, 3 refused, 130 interrupted; `--json` prints one `Rollout` document however it ends.
- Bootstrap resumes: what the store names decides, not what the nodes look like. A run that was interrupted, or nodes that were recreated, carry on from the cluster the store holds: roles already active are skipped, the namespaces and workflows are kept. A store that holds another cluster is `refused.datastore_in_use`; a node with `temporal@*` units next to an empty store is `refused.node_in_use`; a port held by another process is `refused.ports_in_use`, with that process. Exit 3, nothing changed.
- `tops -e <env> status`: every node and role (active or not, in its ring in every frontend's view), the rings, the shards history owns, and the store with its schema versions. Healthy exits 0; unhealthy exits 5 with each problem and the command to look at next. An unreachable node is a row and a problem, not a failure; the rest is still read. `--json` prints a `Status` document.
- `tops -e <env> ns [list]`: each namespace's state, retention, running workflows and who manages it (`spec`, `system`, `unmanaged`), and what `ns ensure` would do (`+` create, `~` retention change). `--json` prints a `Namespaces` document. Exit 5 when no frontend answers.
- `tops -e <env> ns ensure [-y]`: under the lock, creates the spec's missing namespaces and sets the retention of those that differ, through the first frontend, then waits until every frontend lists them so (30 s, `rollout.namespace_unseen`). A namespace the spec does not name is never changed or deleted. Nothing to do exits 0 without asking (`--json`: `result: "nothing"`).
- Every run that changes a cluster has a run log, one JSON record per line in `${XDG_STATE_HOME:-~/.local/state}/tops/runs/`, from who started it to how it ended, each step with its time; errors name it; the newest 100 are kept. `--debug` copies it to stderr.
- On a terminal, the live line on stderr shows the steps running now and for how long; each step gets its line on stdout as it ends. A reader that goes away (`tops … | head`) does not stop a run.
- `temporal.mirror`: nodes download the Temporal releases from a mirror that serves GitHub's paths; the checksums still come from GitHub over TLS, and the node checks every archive against them.
- The cluster lock: a lease on every node, taken in spec order and renewed every 30 s. A second run is `lock.held` (exit 3), naming who holds it and since when; a run that loses its lease stops with `lock.lost`. A lease nobody renews expires 2 min after its last renewal; Ctrl-C and SIGTERM release it.
- `make e2e` runs the whole T3 acceptance on VPSLAB, from a reset lab: bootstrap in under 5 minutes, status, a node down, a bootstrap killed and resumed, recreated nodes with a workflow that completes, a used datastore refused, `ns ensure` both ways, and the lock. The reports are attached to this release.
- The sizing constants are measured on VPSLAB for Temporal 1.31, and `validate` refuses a pinned `memoryMax` below a role's measured floor.

### Changed

- The help groups the read-only commands under `Look:` (`status`, `ns`).

### Fixed

- Built with Go 1.26.12 and `golang.org/x/net` v0.64.0 for GO-2026-7049, GO-2026-7051 and GO-2026-7052.
- A release download fails after 60 s without data, instead of after 10 min in all.

### Node helper

- The node helper's `stage` op, which `bootstrap` will run: it creates the `temporal` system user (home `/var/lib/temporal`, 0750, no shell) and installs the server and CLI releases. The workstation reads each archive's sha256 from the release's `checksums.txt` over TLS; the node downloads the archive and refuses one that does not match (`release.checksum`). Only the named binaries are extracted, into a temporary directory renamed into place, so a half-installed release never looks installed. `/opt/temporal/current` is set on the first install only; the newest 3 server releases are kept. A second run changes and downloads nothing.
- Helper ops time out after 60 s, `stage` and `schema` after 10 min. The helper ends its own op then, so a fenced op never holds the node longer, even when the workstation is gone; the workstation waits 15 s more for the answer.
- The node helper's `schema` op: with the staged release's `temporal-sql-tool`, it creates each database the workstation found missing, versions it from 0.0 and migrates it to the schema the tool embeds; a second run changes nothing. The password reaches the tool only as `SQL_PASSWORD`, never in argv; a failed step is `schema.failed` with every error the tool logged, PostgreSQL's reason first, the password masked also as a connection URL escapes it. Helper `schema` times out after 10 min.
- The node helper's `lock` op: a lease in `/var/lib/tops/lock` (TTL by the node's clock) that a run acquires, renews and releases. Another run's live lease is refused with its holder; a free or stale one is taken only after a fenced op still running on the node has ended; a renewal past the TTL is refused; a run never releases another's lease. The lease always names the request's run id.
- Fencing: `stage` and `schema` run only for the run whose lease is the node's and live, and hold the fence until they end; otherwise they change nothing and fail `lock.lost`, saying that no run holds the node, which run does, or how long ago the lease expired. `make helper-test` takes the lease before staging, and checks the refusal through SSH.
- An acquire that would take a free or stale lease while the previous run's fenced op is still writing waits for it, at most the op's 60 s, then fails `lock.busy` naming that run. The workstation holds the lock for a run (`bootstrap` and `apply` will use it): it acquires every node in spec order; another run's live lease is `lock.held` (exit 3) naming its command, operator, run and node, and how long ago it started and was last renewed, by that node's clock, after releasing the nodes already taken; `lock.busy` is exit 3 too. The lease is renewed every 30 s per node; a node that refuses a renewal ends the run with `lock.lost`, naming the node and the run that took over. Release frees every node on any exit, an interrupt included. `make helper-test` races four runs for one node (exactly one wins, the others are told which) and shows a takeover waiting for a stage that outlived its lease.
- The node helper's `write` op: it saves every path it is about to change in `/var/lib/tops/snapshots/<apply-id>/` (contents by sha256, root's alone; a path keeps the state before the apply's first write), then puts each file in place atomically and durably (temporary file, `fsync`, rename, directory `fsync`) with its mode, owner and group, and removes the paths no longer rendered. A file already as wanted is left alone; a write that changes nothing saves no snapshot. Only the lease holder writes, and only the files render makes; contents never reach the response or the log.
- The node helper's `restore` op: brings back every path an apply changed, from its snapshot: content, mode, owner and group, link or absence. Every saved content is checked before the first change (`snapshot.missing` otherwise), and the live state is saved first, so a restore can be undone. `write` keeps the newest 10 snapshots. Both remove the temporary files a killed write left. `make helper-test` kills the helper mid-write: the file is the old one or the new one, never a part.
- The node helper's `service` op: `start`, `stop`, `restart`, `enable-now` and `disable-now` on a role's `temporal@<role>.service`, through systemd's D-Bus API. It waits for each job's result: one that ends other than `done` is `systemd.job_failed` with the result, although the call itself succeeded. Every start and restart runs a daemon-reload first, so a role always starts with its files as they are now: systemd notices a changed unit file by itself, but not a drop-in added next to it. Enabling and disabling are followed by a reload too; `disable-now` stops first, so a unit that would not stop stays enabled. `make helper-test` writes a `MemoryMax` drop-in for history: after the restart history has it, down to its cgroup, matching does not, and restoring the apply takes it away. Only the lease holder acts, and only on a role's unit; the result is the unit's state after the job. `service` times out after 5 min. `make helper-test` runs every action on a real systemd and a start that fails.
- `/var/lib/tops/applied.json` records what tops last wrote on a node: `write` and `restore` record each file's sha256, mode, owner and group (a restored file as the snapshot brought it back), and forget removed ones; `service` records the roles `enable-now` enabled and forgets those `disable-now` disabled. A write that changes no file still records, so the retry of a write whose record failed fixes it; the apply id is the last one that changed the record. `service` now needs an apply id. `facts` reads it back.
- The node helper's `history` op: `append` keeps a run's record (who, what, when, each changed path with its sha256 before and after, the roles restarted, started and stopped, the result) in `/var/lib/tops/history/<apply-id>.json`, root's alone, named by the request's run and apply id; only the lease holder appends, and a retry replaces the run's record. The newest 100 are kept, the run's own always. `list` returns the newest first (20, at most 100), each saying whether its snapshot is still on the node, and needs no lease. A record holds no content: an unknown field, or a hash that is not a sha256, is `helper.bad_request`.
- The node helper sets umask 022, so a sudo with umask 077 no longer keeps the temporal user out of the directories tops creates.
- `plan` validates every role's files with the spec's `temporal-server` on each node where that release is staged: `render-config` with exactly the role's environment (its output, which holds the password, is discarded) and `validate-dynamic-config`, in `/run/tops/<run-id>/`, removed afterwards. `temporal@.service` and each role's drop-in go through `systemd-analyze verify` as systemd will load them, without the unit files already on the node; a setting systemd would ignore is `refused.render_rejected` naming the file and line. A file the release refuses is `refused.render_rejected` (exit 3) naming the file, the release, the node and Temporal's whole message, with secrets masked, also where YAML quotes a value shortened to its first 7 characters. The header says `validated with temporal-server <v> on <n> nodes` only when every node accepted; a node without the release says `not validated: <v> not staged`.
- `make helper-test` validates every golden render with the real `temporal-server` 1.31.3 and the container's systemd, and a broken config, dynamic config and drop-in per role and a broken unit, in the test container, and migrates both databases on PostgreSQL 17 from the node: created, then a no-op second run, pre-created ones owned by a user without CREATEDB, and a wrong password; the release is checked against `checksums.txt` and cached in `.cache/releases/`.

## [0.2.0] - 2026-11-20

### Added

- `tops -e <env> plan`: shows, per node and role, every file apply would create, update or remove (with a unified diff), which roles would start, stop or restart, and drift: files edited by hand since tops last wrote them. It changes nothing on a node (checked by the e2e suite). Exit 0 nothing to do, 2 changes or drift pending, 3 a refusal, 5 PostgreSQL unreachable. `--json` prints a `Plan` document. `temporal.env` diffs by key: values are `***`, a changed one `*** (changed)`; no secret appears on the page or in JSON.
- `tops -e <env> capacity`: each node's detected memory and cores (from its cgroup), each role's `MemoryMax`, `MemoryHigh`, `GOMEMLIMIT`, `CPUWeight` and database pools, the shard headroom if a history node fails, and the PostgreSQL connection budget. `--json` prints a `Capacity` document. The sizing constants are placeholders until measured on VPSLAB; the page says so.
- `nodes[].pin.<role>` fixes a role's `memoryMax`, `cpuWeight`, `dbPool` or `dbVisibilityPool` on one node instead of the formula.
- Refusals before anything is written: `refused.node_too_small`, `refused.headroom` and `refused.db_budget` (exit 3).
- Rendering per role: `/etc/temporal/<role>.yaml`, `<role>.env` (`GOMEMLIMIT`, `GOMAXPROCS`), `dynamicconfig-<role>.yaml` (the merged settings that role reads), `temporal@<role>.service.d/limits.conf`, the shared `temporal.env` and `temporal@.service`. Ports come from one table; any password stays valid YAML (`{{ env "TOPS_PG_PASSWORD" | quote }}`); roles find frontends through membership (no `publicClient`).
- SSH to the nodes: host keys only from `ssh.knownHosts` (no trust on first use, `ssh.host_key_unknown`), `ssh.key` or the agent, never a password; bounded dial, keepalive, preflight (`uname -m`, `sudo -n`).
- The node helper is uploaded once per build to `/usr/local/lib/tops/<sha16>/tops` and called over SSH with the request on stdin; every command tops sends a node is one of a fixed list. A released tops fetches the helper for another architecture from its release and checks it against `checksums.txt`.
- `tops -e <env> version` reports each node's helper; `--debug` logs every command tops runs and the helper's own log on stderr.
- PostgreSQL's connection limits are read through an SSH tunnel from the first node, never directly from the workstation.
- `make e2e` resets VPSLAB and runs the T2 acceptance against the binary; the reports are attached to this release.

### Fixed

- Built with Go 1.26.11 for the standard library's `net/http` fixes; `make vuln` scans with the toolchain in `go.mod`.

## [0.1.0] - 2026-11-12

### Added

- `tops` root command with help grouped by purpose; a group appears once it has commands.
- `tops version` and `tops completion`.
- Documented exit codes; Ctrl-C and SIGTERM cancel the run instead of killing it.
- Errors print as what happened, why, and how to fix it, on stderr.
- Unknown commands, flags and extra arguments exit 4 with a `usage.invalid` error.
- Coloured status marks on terminals; plain output for pipes, `NO_COLOR` and `TERM=dumb`.
- `--json`: failures print one `{"kind": "Error", ...}` document on stdout.
- `--no-color`: plain output on a terminal.
- `tops validate --json`: one `{"kind": "Validation", ...}` document with every problem's path and message.
- `tops version` prints the build's version, commit and Go version; `--json` prints a `Version` document.
- Nodes list the roles they run (`roles: [frontend, history, matching, worker]`); `validate` checks each role and that every role runs on some node.
- `tops -e <env> validate`: finds the fleet root (`TOPS_ROOT`, else the nearest parent with `environments/`) and checks `environments/<env>/cluster.yaml` offline; lists every problem; exits 4 when invalid. There is no default environment. Success prints ✓ environments/<env> is valid:
  cluster ..., N nodes, M roles; --json names env and cluster.
- `validate` checks `environments/<env>/secrets.env`: a regular file, mode 0600, owned by you (`secrets.mode`); one literal `KEY=VALUE` per line with every key the spec needs (`secrets.invalid`). Errors name the line and key, never the value.
- `tops knobs [text]`: searches the 567 dynamic-config settings of Temporal 1.31 offline, keys first, then descriptions. An exact key (any case) shows its type, precedence, roles and default; `-v` adds its constraints, Go source and a static hot/restart hint. No match suggests the closest keys. `--json` prints a `Knobs` document. Each setting shows `apply`: `hot` or `restart` for the keys the fleet sets (`internal/catalog/class-1.31.yaml`, citing the call site that reads them), else `unknown`, which plan restarts; `-v` shows the evidence and lab status.
- `validate` checks the dynamic-config files: `base/common.yaml`, `base/<role>.yaml` and `environments/<env>/overrides.yaml`, against the catalog of the spec's Temporal minor. Unknown keys (with the closest ones), wrong types, constraints the setting does not take, a key in a role file that role does not read, and stop settings that add up to systemd's `TimeoutStopSec` are errors, each with its file and line. A key in both `common.yaml` and a role file is a `!` warning and does not change the exit code.
- `tops knobs <key> -e <env>` shows where the key gets its value in that environment: the default, `base/common.yaml`, each `base/<role>.yaml`, the overrides, and what each role that reads it runs, from which file. `--json` adds `layers` to each setting. With `-e`, the catalog is that of the spec's Temporal minor.
- `tops diff <from> <to>` compares two environments offline, with defaults applied: `temporal`, `namespaces` and every overrides key decide the exit code (2 when any differs, else 0). `-v` lists the by-design differences such as nodes and persistence, which never affect it. `--json` prints an `EnvDiff` document. Both environments must be valid; `-e` is refused.
- `tops init <env>` creates `environments/<env>/` from a commented template, starting a fleet repo in the working directory when there is none: `cluster.yaml`, an empty `overrides.yaml`, a 0600 `secrets.env` with its keys commented, and any missing `base/` file. It never overwrites a file, and refuses an existing environment (`spec.env_exists`). `--json` prints an `Init` document.
- `validate` warns when git would commit `environments/<env>/secrets.env`, including one that is already tracked. Add `environments/*/secrets.env` to the fleet repo's `.gitignore`. Outside a git repository, or without git, the check is skipped.
- `make generate` rebuilds each settings catalog from Temporal's source; CI fails if the committed catalog is stale.
- `make cover` fails below 80% statement coverage overall, or below 90% for `safety`, `plan` and `sizing`; `make check` and CI run it.
- Releases: linux amd64/arm64 and darwin arm64 archives with shell completions, `checksums.txt`, SBOMs and build attestations. `go install` reports its module version.
- A hidden `tops node <op>` command: the node helper later versions run over SSH (`hello`, `facts`). It is internal, not for direct use, and its protocol may change.

[Unreleased]: https://github.com/2SSK/tops/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/2SSK/tops/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/2SSK/tops/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/2SSK/tops/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/2SSK/tops/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/2SSK/tops/releases/tag/v0.1.0
