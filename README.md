# tops

### Temporal Orchestration Tool for SREs

tops is a Go-based CLI for deploying, operating, and investigating self-hosted Temporal clusters on Linux servers.

The goal is to manage Temporal infrastructure through a declarative configuration instead of a collection of manual commands and deployment scripts.

### Goals

- **Declarative configuration**
- **Plan before applying**
- **Safe operations**
- **Remote management**
- **Operational visibility**
- **Incremental deployments**

### Architecture

- **CLI**: Runs on your workstation, reads configuration, plans changes, coordinates operations, and presents results.
- **Node helper**: Runs on a remote server to execute explicitly requested operations and return results.

## Quickstart

tops 0.3 installs a Temporal cluster on Ubuntu 24.04 nodes over SSH, shows its health and keeps its namespaces as the spec says. Changing a running cluster (`apply`, rollback) comes in 0.4.

Install a [release](https://github.com/2SSK/tops/releases), or with Go 1.26 or newer:

```sh
go install github.com/2SSK/tops/cmd/tops@latest
```

Start a fleet repo with its first environment:

```sh
mkdir fleet && cd fleet && git init
echo 'environments/*/secrets.env' > .gitignore
tops init lab
```

Edit `environments/lab/cluster.yaml` (nodes and their roles, PostgreSQL, SSH, namespaces), set the password in `environments/lab/secrets.env`, then:

```sh
tops -e lab validate                  # every problem, with its file and line; offline
tops -e lab capacity                  # each role's limits, the shard headroom, the database budget
tops -e lab plan                      # every file, per node and role, that bootstrap would write
tops -e lab bootstrap                 # install and start every role, stage by stage; asks first
tops -e lab status                    # every node and role, the rings, the shards, the store; exit 5 when unhealthy
tops -e lab ns                        # the namespaces, and what ns ensure would change
tops -e lab ns ensure                 # create and update the spec's namespaces
```

Offline, without a node:

```sh
tops knobs cacheTTL                   # search Temporal's dynamic-config settings
tops knobs history.cacheTTL -e lab    # where that key gets its value in lab
tops diff lab staging                 # exit 2 when promotable values differ
```

Every command takes `--json` and has documented exit codes: 0 success, 1 failed, 2 differences to report, 3 refused, 4 invalid input, 5 unhealthy, 130 interrupted. Commands that change a cluster hold a lock on every node and keep a run log.

Temporal 1.31 is supported today; 1.30 specs are accepted but `validate` reports that their catalog is not there yet.

## License

MIT — see [LICENSE](LICENSE).
