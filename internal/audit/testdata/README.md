# Audit fixtures

Two runs of the lab, recorded by `test/e2e/audit-fixture.sh <name> <rate>` on 2026-12-27, from which
`Measured` (thresholds.go) is set. Each directory holds every role's two scrapes, 15 s apart, of the
families `internal/audit` reads, gzipped, the window between them, and how omes' run ended.

| Field     | Value                                                                       |
| --------- | --------------------------------------------------------------------------- |
| Temporal  | 1.31.3 on the lab's three nodes, as `make e2e` bootstrapped it (v0.4.0)     |
| Load      | omes `b82187e4a82d9c30e82bd7c1c29d7e7bfabbf611`, `workflow_with_single_noop_activity`, Go worker on the workstation, against vps-01's frontend, `--max-concurrent 200`, 3 minutes |
| Scrapes   | 90 s into the load, every role at once, then again 15 s later               |
| healthy   | 5 workflows/s, the sizing reference rate (internal/sizing/testdata); window 15.6 s |
| saturated | 10 workflows/s, double; window 15.8 s                                       |

omes completed both runs without a failed iteration.

## What each layer measured

| Layer       | Figure                    | healthy | saturated |
| ----------- | ------------------------- | ------- | --------- |
| frontend    | p99, long polls left out  | 95 ms   | 310 ms    |
| history     | p99 of a task in queue    | 150 ms  | 476 ms    |
| matching    | polls matched at once     | 100%    | 88%       |
| persistence | p99, every role's calls   | 48 ms   | 165 ms    |
| pools       | busiest, in use throughout | 1 of 30 | 0 of 5   |
| errors      | server's, both layers     | none    | none      |

## Thresholds

Each latency and the sync ratio warns past a point nearer the healthy run and fails past one nearer the
saturated run, both between them: the reference rate is healthy, double is not.

| Threshold       | Warn   | Fail   |
| --------------- | ------ | ------ |
| frontend p99    | 150 ms | 250 ms |
| history p99     | 250 ms | 400 ms |
| sync ratio      | 97%    | 92%    |
| persistence p99 | 80 ms  | 140 ms |

Neither run had a server error, a task older than the window in a backlog, or a pool near full: those
are rules, not measurements. Errors warn at 0.1% of requests and fail at 1%; a backlog task older than the
window warns; a pool at 80% in use through the window warns, and full through it fails (a pool of three
full at one scrape is a moment, not a wait).

A run of `tops audit` while omes ran at each rate, its own windows rather than these, agreed: at 5/s every
layer healthy (frontend 96 ms, history 160 ms, 99% at once, persistence 52 ms); at 10/s the frontend warned
(199 ms) and history (457 ms), matching (81%) and persistence (145 ms) failed.
