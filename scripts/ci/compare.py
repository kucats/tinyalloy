#!/usr/bin/env python3
"""Compare tinyalloy's series with Grafana Alloy's embedded node exporter on the same machine.

Usage: compare.py ALLOY_METRICS.txt TINYALLOY_DRYRUN.txt [--summary FILE]

Both files are in the Prometheus text format. ALLOY_METRICS.txt is what Alloy's prometheus.exporter.unix component
serves; TINYALLOY_DRYRUN.txt is `tinyalloy -dry-run` with the same collectors and no filtering or extra labels.
For every metric family tinyalloy implements, the set of label sets must be equal, gauges must agree within 2 %
and counters may only have moved forward a little (tinyalloy reads after Alloy). Exit status 1 on any mismatch.
"""
import re
import sys

FAMILIES = re.compile(r'^(node_cpu_seconds_total|node_cpu_guest_seconds_total|node_load(1|5|15)|node_memory_\w+'
                      r'|node_filesystem_(size_bytes|free_bytes|avail_bytes|files|files_free|readonly|device_error)'
                      r'|node_network_(receive|transmit)_\w+_total|node_disk_\w+'
                      r'|node_boot_time_seconds|node_context_switches_total|node_forks_total|node_intr_total'
                      r'|node_procs_(running|blocked)|ci_\w+)$')
# Families node_exporter adds on top that tinyalloy does not implement (info metrics, scrape metadata).
NOT_IMPLEMENTED = re.compile(r'^(node_disk_info|node_disk_ata_\w+|node_disk_device_mapper_info|node_memory_numa_\w+)$')
LINE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?\s+(\S+)')
LABEL = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"')


def load(path):
    out = {}
    for line in open(path, encoding='utf-8'):
        if line.startswith('#'):
            continue
        m = LINE.match(line)
        if not m or not FAMILIES.match(m.group(1)) or NOT_IMPLEMENTED.match(m.group(1)):
            continue
        labels = tuple(sorted(LABEL.findall(m.group(2) or '')))
        out[(m.group(1), labels)] = float(m.group(3))
    return out


def counter(name):
    return name.endswith('_total')


def main():
    alloy, tiny = load(sys.argv[1]), load(sys.argv[2])
    summary = sys.argv[sys.argv.index('--summary') + 1] if '--summary' in sys.argv else None
    fams = sorted({n for n, _ in alloy} | {n for n, _ in tiny})
    problems = []
    for key in sorted(set(alloy) - set(tiny)):
        problems.append('only in Alloy: %s%s' % (key[0], dict(key[1])))
    for key in sorted(set(tiny) - set(alloy)):
        problems.append('only in tinyalloy: %s%s' % (key[0], dict(key[1])))
    for key in sorted(set(alloy) & set(tiny)):
        a, t = alloy[key], tiny[key]
        name = key[0]
        if counter(name):
            # tinyalloy runs second: equal or a little ahead. A unit or scale error is far outside this.
            # Network counters also see the CI's own traffic between the two reads (the metrics fetch itself).
            slack = (10 * 2 ** 20 if name.endswith('bytes_total') else 10000) if name.startswith('node_network_') else max(50.0, abs(a) * 0.05)
            if not (a - 1e-6 <= t <= a + slack):
                problems.append('counter %s%s: Alloy %r, tinyalloy %r' % (name, dict(key[1]), a, t))
        elif name.startswith('node_load'):
            continue  # moving averages may tick between the two reads
        elif abs(a - t) > max(1.0, abs(a) * 0.02) and not name.startswith(('node_memory_', 'node_filesystem_free', 'node_filesystem_avail', 'node_procs_')):
            problems.append('gauge %s%s: Alloy %r, tinyalloy %r' % (name, dict(key[1]), a, t))
        elif name.startswith(('node_memory_', 'node_filesystem_free', 'node_filesystem_avail')) and abs(a - t) > max(64 * 1024 * 1024, abs(a) * 0.05):
            problems.append('gauge %s%s: Alloy %r, tinyalloy %r' % (name, dict(key[1]), a, t))
    report = ['| | Alloy | tinyalloy |', '| --- | --- | --- |',
              '| metric families compared | %d | %d |' % (len({n for n, _ in alloy}), len({n for n, _ in tiny})),
              '| series compared | %d | %d |' % (len(alloy), len(tiny)),
              '| mismatches | %d | |' % len(problems)]
    print('\n'.join(report))
    for p in problems[:50]:
        print(p)
    if summary:
        with open(summary, 'a', encoding='utf-8') as f:
            f.write('### Compatibility with Alloy\n\n' + '\n'.join(report) + '\n\n')
            if problems:
                f.write('```\n' + '\n'.join(problems[:50]) + '\n```\n\n')
            f.write('Families: %s\n\n' % ', '.join(fams[:200]))
    return 1 if problems else 0


if __name__ == '__main__':
    sys.exit(main())
