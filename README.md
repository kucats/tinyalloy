# tinyalloy

A tiny host-metrics agent for small Linux machines. It reads the usual node metrics straight from `/proc` and
`statfs`, with the same metric names, label names and units as the
[Prometheus node_exporter](https://github.com/prometheus/node_exporter), and ships them with
[Prometheus remote write](https://prometheus.io/docs/specs/remote_write_spec/) 1.0 to a remote-write receiver
(see [Compatibility](#compatibility) for what has been tested).

One static binary of about 6.5 MB, no dependencies at run time, about 18 MB of memory including its own code
(measured in a live run, see below).

## The problem it solves

A common setup for shipping host metrics is Grafana Alloy with its embedded node exporter and a
`prometheus.remote_write` block. It works well, but the Alloy binary is large: the build we measured is about
**600 MB** on disk. Its executable pages are file-backed, and on Linux they are charged to the service's memory
cgroup together with its heap. (Measured with Alloy v1.22.0, x86_64 package.)

On small machines it is natural to cap a metrics agent with systemd, for example `MemoryHigh=96M`. With a binary
that size the cap is smaller than the code the agent touches while it runs. The kernel keeps reclaiming those
code pages to stay under the limit, and the agent immediately faults them back in from disk. Nothing crashes and
the process looks small (its RSS was a few MB), but the disk is busy all the time:

| what we saw on small VMs (1–2 GB RAM) with `MemoryHigh=96M` | |
| --- | --- |
| disk reads caused by the agent | 200–330 MB/s, continuously |
| iowait | 63–91 % |
| data read by one agent in 2 days 8 hours | 42 TB |
| agent memory needed to stop the re-reads | ~320 MB (42 MB anonymous + 275 MB file pages) |

Raising the limit stops the thrashing, but then a third of a 1 GB machine goes to the metrics agent. For the
handful of series most hosts actually ship (CPU, load, memory, filesystems, network, disks) that is a lot.

tinyalloy does only that job:

| | Alloy (embedded node exporter + remote write) | tinyalloy |
| --- | --- | --- |
| binary | ~600 MB | ~6.5 MB |
| cgroup memory in steady state | ~320 MB needed to avoid re-reads | 18 MB, peak 21 MB (anon 11 + file 6.6) |
| disk reads after start | 200–330 MB/s under a 96M cap | flat (7.7 MB read once at start) |
| CPU | — | 0.31 s in 5 minutes (≈0.1 % of one core) |

(tinyalloy: a 1 vCPU / 923 MiB VM, `MemoryHigh=48M`, 15 s interval, 43 series, 5 minutes of real sends over TLS
to a hosted remote-write endpoint: 817 samples accepted, 0 rejected. The queue was never under pressure in that
run; with the default 2 h age bound a long outage holds at most ~2 h of samples, about 21,000 for 43 series.)

### Results after switching a small fleet

We replaced Alloy with tinyalloy on 11 Linux VMs that ship the same series (0.9–7.5 GB RAM; same collectors,
filtering and labels). Agent memory is the unit's cgroup `memory.current` (anonymous plus file pages, which
includes the agent's own code):

| VM RAM | hosts | Alloy (limit raised so it no longer re-read itself) | tinyalloy (5–36 min after start) |
| --- | --- | --- | --- |
| ~0.9 GB | 6 | 284–321 MB each | 9.9–20.1 MB each |
| ~2 GB | 2 | 348–369 MB each | 17.6–18.8 MB each |
| ~7.5 GB | 3 | 78–366 MB each | 11.7–14.1 MB each |
| **total** | **11** | **~3,140 MB** | **~162 MB (−95 %)** |

Peaks stayed under 23 MB on every host. On the 7.5 GB hosts Alloy's own file pages are sometimes charged
elsewhere, which is why its figure varies there.

**How to tell whether you have the problem:** compare the agent unit's `memory.current` with its `MemoryHigh`, and
watch `read_bytes` in `/proc/<pid>/io` or `bi` in `vmstat 1`. If the unit sits at its limit while the process
reads hundreds of MB per second, the cap is too small for the binary.

## What it does

Every `scrape_interval` (default 15 s):

1. **Collect** with the enabled collectors (each mirrors the node_exporter collector of the same name):

   | collector | metrics |
   | --- | --- |
   | `cpu` | `node_cpu_seconds_total{cpu,mode}` (and `node_cpu_guest_seconds_total{cpu,mode}` with `"cpu_guest": true`) |
   | `loadavg` | `node_load1`, `node_load5`, `node_load15` |
   | `meminfo` | `node_memory_<Field>_bytes` (and unitless fields such as `node_memory_HugePages_Total`) |
   | `filesystem` | `node_filesystem_{size,free,avail}_bytes`, `node_filesystem_files{,_free}`, `node_filesystem_readonly`, `node_filesystem_device_error` `{device,fstype,mountpoint}` |
   | `netdev` | `node_network_{receive,transmit}_<field>_total{device}` |
   | `diskstats` | `node_disk_*` counters of `/proc/diskstats` `{device}` |
   | `stat` | `node_boot_time_seconds`, `node_context_switches_total`, `node_forks_total`, `node_intr_total`, `node_procs_running`, `node_procs_blocked` |
   | `textfile` | every `*.prom` file in `textfile_dir` (Prometheus text format) |

   The default exclusions are node_exporter's: pseudo filesystems and `/dev`, `/proc`, `/sys` mounts; partition,
   loop and ram block devices. `statfs` runs with a timeout, so a hung network mount reports
   `node_filesystem_device_error 1` instead of stalling the scrape.
2. **Filter**: keep metrics whose name matches `keep_metrics`, drop samples whose label matches a `drop` rule, then
   set the fixed `labels`. Regexes are fully anchored, as in Prometheus relabelling. An `up` sample is added
   (disable with `"up_metric": false`).
3. **Send** with remote write 1.0: protobuf `WriteRequest`, snappy, basic auth. Samples wait in a FIFO queue in
   memory, bounded by age (`max_sample_age`, default 2 h) and size (`max_queued_samples`). The oldest go first;
   5xx, 429 and network errors back off exponentially (`min_backoff` … `max_backoff`); any other 4xx drops that
   batch. The password file is read again before every send, so a rotated secret needs no restart.

There is no write-ahead log: samples queued in memory are lost if the process stops.

## Compatibility

The goal is that dashboards and queries written for node_exporter keep working, and that switching an existing
host from Alloy (or node_exporter + a remote-write agent) does not create new series. For the collectors above,
with the same filtering, tinyalloy produced exactly the same set of series names and label sets as Alloy's
embedded node exporter (v1.22.0) on every host we compared (three VM types: 43, 51 and 52 series), with the same
values (gauges within the time between the two reads, counters within a fraction of a percent).

Tested receivers: Prometheus 3.x with `--web.enable-remote-write-receiver` (CI, every push) and Grafana Cloud's
hosted Prometheus endpoint (live run above); requests also decode with Prometheus' own `prompb` package. Other
remote-write 1.0 receivers (Mimir, VictoriaMetrics, Thanos) should work but have not been tried yet; reports welcome.

**Checked on every push and weekly in CI** ([`scripts/ci/interop.sh`](scripts/ci/interop.sh)): Grafana Alloy (pinned
release, checksum-verified) and tinyalloy run on the same GitHub runner with the same collectors; the job fails unless
both expose the same series with the same values ([`scripts/ci/compare.py`](scripts/ci/compare.py)), tinyalloy's
samples arrive in a real Prometheus with the remote-write receiver enabled, and its peak RSS stays under 40 MB. The job
summary records resource use side by side; a typical run: Alloy 1.22.0 579 MB binary, 220 MB peak RSS, 0.33 s CPU in
60 s; tinyalloy 8 MB (unstripped CI build), 10 MB, 0.05 s; 111 metric families / 218 series identical.

Only the collectors listed are implemented. Anything else node_exporter offers (hwmon, systemd, pressure, …) is not.

## Install

```sh
make            # builds ./tinyalloy for the current platform
make linux      # dist/tinyalloy-linux-{amd64,arm64}, static (CGO off)
```

Copy the binary to `/usr/local/bin/tinyalloy`, write `/etc/tinyalloy/config.json` (see
[`examples/config.json`](examples/config.json)), put the remote write password in a file readable only by the
service, and install [`examples/tinyalloy.service`](examples/tinyalloy.service).

Before switching, compare with the agent you have: `tinyalloy -config … -dry-run` prints the filtered series
once and sends nothing. Run only one writer per host with the same labels, or the receiver may reject samples as
out of order: stop the old agent, then start tinyalloy.

## Configuration

```json
{
  "collectors": ["cpu", "loadavg", "meminfo", "filesystem", "netdev", "diskstats", "textfile"],
  "scrape_interval": "15s",
  "textfile_dir": "/var/lib/node_exporter/textfile_collector",
  "keep_metrics": "up|node_cpu_seconds_total|node_load[0-9]+|node_memory_(MemAvailable|MemTotal)_bytes|node_filesystem_(avail|size)_bytes|node_network_(receive|transmit)_bytes_total",
  "drop": [
    {"label": "mode", "regex": "user|system|nice|irq|softirq"},
    {"label": "device", "regex": "lo|veth.*|docker.*|br-.*"},
    {"label": "fstype", "regex": "tmpfs|overlay|squashfs"}
  ],
  "labels": {"job": "node", "instance": "host-01"},
  "remote_write": {
    "url": "https://prometheus.example.com/api/v1/write",
    "username": "12345",
    "password_file": "/etc/tinyalloy/password",
    "timeout": "30s",
    "max_samples_per_send": 500,
    "max_sample_age": "2h",
    "min_backoff": "1s",
    "max_backoff": "30s"
  }
}
```

| key | default | meaning |
| --- | --- | --- |
| `collectors` | all but `stat` | collectors to run |
| `scrape_interval` | `15s` | how often to collect and send |
| `textfile_dir` | (none) | directory of `*.prom` files for the `textfile` collector |
| `keep_metrics` | (keep all) | anchored regex on the metric name |
| `drop` | none | `{label, regex}`: drop a sample when that label fully matches (`__name__` for the metric name) |
| `labels` | none | labels set on every sample (overwriting) |
| `up_metric` | `true` | add `up 1` each cycle |
| `memory_limit_mib` | `24` | Go runtime soft memory limit |
| `log_stats_every` | `1h` | log sent/queued/dropped counters |
| `proc_root`, `mounts_file` | `/proc`, `/proc/1/mounts` | for containers that mount the host's procfs elsewhere |
| `statfs_timeout` | `5s` | per-mount statfs timeout |
| `cpu_guest` | `false` | also emit `node_cpu_guest_seconds_total` (off, as in Alloy's embedded exporter) |
| `filesystem_mount_points_exclude`, `filesystem_fs_types_exclude`, `diskstats_devices_exclude` | node_exporter's | anchored regexes overriding the defaults |
| `remote_write.url` | required | remote write endpoint |
| `remote_write.username`, `password_file` | none | basic auth; the file is re-read before every send |
| `remote_write.headers` | none | extra request headers |
| `remote_write.max_queued_samples` | `200000` | queue size bound; the oldest samples are dropped first |

Unknown keys are rejected, so a typo fails at start instead of being ignored.

## Flags

```
-config PATH   configuration file (default /etc/tinyalloy/config.json)
-dry-run       collect once, print the filtered series, send nothing
-once          collect and send once, then exit (non-zero if the send failed)
-version       print the version
```

## Not affiliated

tinyalloy is an independent project. It is not affiliated with or endorsed by Grafana Labs or the Prometheus
project; "Alloy", "Grafana" and "Prometheus" are mentioned only to describe compatibility and the problem above.

## License

Apache License 2.0, see [LICENSE](LICENSE).
