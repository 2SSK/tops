#!/usr/bin/env bash
# T5.3: one audit fixture. Runs omes at <rate> workflows/s against vps-01's frontend for 3 minutes
# and, 90 s in, scrapes every role's metrics port on every node twice, 15 s apart: what tops
# audit reads. Keeps only the families internal/audit reads, gzipped, so the fixture stays small,
# and of omes' log only how the run ended.
#   usage: test/e2e/audit-fixture.sh <name> <rate>
set -euo pipefail
cd "$(dirname "$0")/../.."

NAME=${1:?usage: $0 <name> <rate>}
RATE=${2:?usage: $0 <name> <rate>}
DIR=internal/audit/testdata/$NAME
ROLES=(frontend:9233 history:9234 matching:9235 worker:9239)
NAMES='service_requests|service_latency|service_error_with_type|task_requests|task_latency_queue|poll_success|poll_success_sync|approximate_backlog_count|approximate_backlog_age_seconds|persistence_requests|persistence_latency|persistence_error_with_type|persistence_sql_in_use|persistence_sql_max_open_conn'
# A family's samples and its TYPE line: without it a histogram reads as untyped series.
FAMILIES="^((# TYPE )?($NAMES)(_bucket|_count|_sum)?[{ ])"

node() { ssh -n -F lab/keys/ssh_config "$@"; }

# scrape writes every role's metrics on every node, all at once, gzipped, as
# <node>-<role>-<at>.prom.gz.
scrape() {
	local jobs=()
	for n in vps-01 vps-02 vps-03; do
		for rp in "${ROLES[@]}"; do
			(node "$n" "curl -sf localhost:${rp#*:}/metrics" 2>/dev/null | grep -E "$FAMILIES" | gzip -9n >"$DIR/$n-${rp%%:*}-$1.prom.gz") &
			jobs+=($!)
		done
	done
	wait "${jobs[@]}" || true # a port that answers nothing is dropped below; omes runs on
	# vps-03 runs neither history nor worker: its ports answer nothing.
	find "$DIR" -name '*.prom.gz' -size -21c -delete
}

rm -rf "$DIR" && mkdir -p "$DIR"
go -C .cache/omes run ./cmd/omes run-scenario-with-worker \
	--scenario workflow_with_single_noop_activity --language go \
	--run-id "audit-$NAME-$(date +%s)" --server-address 10.80.0.11:7233 --namespace default \
	--duration 3m --max-iterations-per-second "$RATE" --max-concurrent 200 >"$DIR/.omes.log" 2>&1 &
omes=$!
trap 'kill "$omes" 2>/dev/null || true' EXIT
sleep 90
a=$(date +%s.%N)
scrape a
b=$(date +%s.%N)
sleep 15
c=$(date +%s.%N)
scrape b
d=$(date +%s.%N)
# Each scrape takes a few seconds: the window is from the middle of the first to the middle of
# the second.
echo "$a $b $c $d" | awk '{printf "%.1f\n", ($3+$4)/2 - ($1+$2)/2}' >"$DIR/window"
wait "$omes" || echo "INVALID: omes failed, see $DIR/.omes.log"
# Only how the run ended: the log has the workstation's paths and host name.
grep -oE "Run completed in .*|FATAL.*" "$DIR/.omes.log" | tail -1 | tee "$DIR/omes.txt"
rm -f "$DIR/.omes.log"
echo "$NAME: rate $RATE, window $(cat "$DIR/window")s, $(ls "$DIR"/*.prom.gz | wc -l) scrapes"
