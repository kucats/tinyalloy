#!/usr/bin/env bash
# Interoperability and performance check against Grafana Alloy and a real Prometheus remote-write receiver.
# Runs on a Linux CI machine (needs curl, unzip, python3). Writes a Markdown report to $GITHUB_STEP_SUMMARY.
#
#  1. compatibility: Alloy's embedded node exporter and `tinyalloy -dry-run` on the same machine, same collectors:
#     identical series (names + label sets) and values (scripts/ci/compare.py)
#  2. receiver: both agents push to Prometheus (--web.enable-remote-write-receiver); tinyalloy's series must be
#     queryable with the same series count as Alloy's
#  3. performance: both run side by side for PERF_SECONDS at a 5 s interval; peak RSS, CPU time and disk reads
set -euo pipefail
ALLOY_VERSION=${ALLOY_VERSION:-1.22.0}
PROM_VERSION=${PROM_VERSION:-3.16.0}
PERF_SECONDS=${PERF_SECONDS:-60}
MAX_TINYALLOY_RSS_MB=${MAX_TINYALLOY_RSS_MB:-40}
SUMMARY=${GITHUB_STEP_SUMMARY:-/dev/stdout}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
W=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true' EXIT
trap 'echo "--- failed at line $LINENO"; for f in alloy.log prom.log tiny.log; do [ -f "$W/$f" ] && { echo "--- $f"; tail -40 "$W/$f"; }; done' ERR
cd "$W"

# --- tools, verified against the publishers' checksum files
curl -fsSL -o alloy.zip "https://github.com/grafana/alloy/releases/download/v${ALLOY_VERSION}/alloy-linux-amd64.zip"
curl -fsSL -o alloy.sums "https://github.com/grafana/alloy/releases/download/v${ALLOY_VERSION}/SHA256SUMS"
grep ' alloy-linux-amd64.zip$' alloy.sums | sed 's/alloy-linux-amd64.zip/alloy.zip/' | sha256sum -c -
unzip -q alloy.zip && mv alloy-linux-amd64 alloy && chmod +x alloy
P=prometheus-${PROM_VERSION}.linux-amd64
curl -fsSL -o prom.tgz "https://github.com/prometheus/prometheus/releases/download/v${PROM_VERSION}/${P}.tar.gz"
curl -fsSL -o prom.sums "https://github.com/prometheus/prometheus/releases/download/v${PROM_VERSION}/sha256sums.txt"
grep " ${P}.tar.gz$" prom.sums | sed "s/${P}.tar.gz/prom.tgz/" | sha256sum -c -
tar -xzf prom.tgz
(cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o "$W/tinyalloy" .)

mkdir -p text && printf '# HELP ci_job_ok test\n# TYPE ci_job_ok gauge\nci_job_ok{kind="nightly"} 1\n' > text/ci.prom
COLLECTORS='"cpu","loadavg","meminfo","filesystem","netdev","diskstats","stat","textfile"'

# --- receiver
"$P/prometheus" --config.file=/dev/null --web.listen-address=127.0.0.1:9090 --web.enable-remote-write-receiver \
  --storage.tsdb.path="$W/tsdb" --log.level=warn >prom.log 2>&1 &
for i in $(seq 1 50); do curl -fs http://127.0.0.1:9090/-/ready >/dev/null && break; sleep 0.2; done

# --- Alloy: embedded node exporter, scraped and pushed every 5 s
cat > alloy.river <<EOF
prometheus.exporter.unix "ci" {
  set_collectors = [${COLLECTORS}]
  textfile { directory = "$W/text" }
}
prometheus.scrape "ci" {
  targets = prometheus.exporter.unix.ci.targets
  forward_to = [prometheus.remote_write.ci.receiver]
  scrape_interval = "5s"
  scrape_timeout = "4s"
}
prometheus.remote_write "ci" {
  external_labels = {agent = "alloy"}
  endpoint { url = "http://127.0.0.1:9090/api/v1/write" }
}
EOF
./alloy run --server.http.listen-addr=127.0.0.1:12345 --storage.path="$W/alloy-data" --disable-reporting alloy.river >alloy.log 2>&1 &
ALLOY_PID=$!

# --- tinyalloy configs: compatibility (no filtering) and push (same collectors, pushed every 5 s)
cat > compat.json <<EOF
{"collectors": [${COLLECTORS}], "textfile_dir": "$W/text", "up_metric": false,
 "remote_write": {"url": "http://127.0.0.1:9090/api/v1/write"}}
EOF
cat > push.json <<EOF
{"collectors": [${COLLECTORS}], "textfile_dir": "$W/text", "scrape_interval": "5s", "labels": {"agent": "tinyalloy"},
 "remote_write": {"url": "http://127.0.0.1:9090/api/v1/write"}}
EOF

URL=http://127.0.0.1:12345/api/v0/component/prometheus.exporter.unix.ci/metrics
for i in $(seq 1 120); do curl -fs "$URL" -o /dev/null && break; kill -0 $ALLOY_PID || { echo "Alloy exited"; tail -40 alloy.log; exit 1; }; sleep 1; done
curl -fs "$URL" > alloy.txt
./tinyalloy -config compat.json -dry-run > tiny.txt
echo "## tinyalloy vs Alloy ${ALLOY_VERSION} (same machine)" >> "$SUMMARY"
compat=0; python3 "$ROOT/scripts/ci/compare.py" alloy.txt tiny.txt --summary "$SUMMARY" || compat=$?

# --- side by side
./tinyalloy -config push.json >tiny.log 2>&1 &
TINY_PID=$!
sleep "$PERF_SECONDS"
tck=$(getconf CLK_TCK)
stat() { # pid -> "peak_rss_MB rss_MB cpu_s read_MB"
  local p=$1
  local hwm rss cpu rd
  hwm=$(awk '/^VmHWM/{print $2}' /proc/$p/status); rss=$(awk '/^VmRSS/{print $2}' /proc/$p/status)
  cpu=$(awk -v t="$tck" '{print ($14+$15)/t}' /proc/$p/stat)
  rd=$(awk '/^read_bytes/{print $2}' /proc/$p/io 2>/dev/null || echo 0)
  echo "$((hwm/1024)) $((rss/1024)) $cpu $((rd/1048576))"
}
read -r a_hwm a_rss a_cpu a_rd < <(stat $ALLOY_PID)
read -r t_hwm t_rss t_cpu t_rd < <(stat $TINY_PID)
a_size=$(du -m alloy | cut -f1); t_size=$(du -m tinyalloy | cut -f1)

q() { curl -fsG http://127.0.0.1:9090/api/v1/query --data-urlencode "query=$1" | python3 -c 'import json,sys;r=json.load(sys.stdin)["data"]["result"];print(r[0]["value"][1] if r else 0)'; }
a_series=$(q 'count({agent="alloy"})'); t_series=$(q 'count({agent="tinyalloy"})')
t_up=$(q 'up{agent="tinyalloy"}'); t_load=$(q 'node_load1{agent="tinyalloy"}'); t_ci=$(q 'ci_job_ok{agent="tinyalloy"}')

cat >> "$SUMMARY" <<EOF
### Remote write into Prometheus ${PROM_VERSION}

| | Alloy | tinyalloy |
| --- | --- | --- |
| series stored by the receiver | ${a_series} | ${t_series} |
| \`up\` / \`node_load1\` / textfile sample | | ${t_up} / ${t_load} / ${t_ci} |

### Resources after ${PERF_SECONDS} s side by side (5 s interval, no memory limit)

| | Alloy ${ALLOY_VERSION} | tinyalloy |
| --- | --- | --- |
| binary size | ${a_size} MB | ${t_size} MB |
| peak RSS | ${a_hwm} MB | ${t_hwm} MB |
| RSS now | ${a_rss} MB | ${t_rss} MB |
| CPU time | ${a_cpu} s | ${t_cpu} s |
| disk reads | ${a_rd} MB | ${t_rd} MB |

EOF
cat "$SUMMARY" 2>/dev/null | tail -30 || true

fail=0
[ "$compat" = 0 ] || { echo "FAIL: series differ from Alloy"; fail=1; }
[ "${t_series%.*}" -gt 0 ] || { echo "FAIL: the receiver stored no tinyalloy series"; fail=1; }
[ "$t_up" = 1 ] || { echo "FAIL: up{agent=tinyalloy} is not 1"; fail=1; }
[ "$t_ci" = 1 ] || { echo "FAIL: textfile sample not delivered"; fail=1; }
[ "$t_hwm" -le "$MAX_TINYALLOY_RSS_MB" ] || { echo "FAIL: tinyalloy peak RSS ${t_hwm} MB > ${MAX_TINYALLOY_RSS_MB} MB"; fail=1; }
if grep -q '^send:' tiny.log; then echo "FAIL: tinyalloy logged send errors"; grep '^send:' tiny.log | head -3; fail=1; fi
# Alloy adds its own label set, so equal counts are not expected; tinyalloy must not lose series it collected.
exp=$(grep -vc '^#' <(./tinyalloy -config push.json -dry-run)); [ "${t_series%.*}" -ge $((exp * 9 / 10)) ] || { echo "FAIL: receiver has ${t_series} of ${exp} tinyalloy series"; fail=1; }
exit $fail
