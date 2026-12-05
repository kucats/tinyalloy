// Package collect reads Linux host metrics straight from procfs and statfs, using the metric names, label
// names, units and default exclusions of the Prometheus node_exporter collectors it mirrors, so dashboards and
// queries written for node_exporter keep working.
package collect

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kucats/tinyalloy/internal/metric"
)

// StatfsResult is the subset of statfs(2) the filesystem collector needs.
type StatfsResult struct {
	Blocks, Bfree, Bavail, Files, Ffree, Bsize uint64
}

// Options locates the files every collector reads. Tests point the roots at testdata.
type Options struct {
	ProcRoot      string // default /proc
	MountsFile    string // default <ProcRoot>/1/mounts, falling back to <ProcRoot>/self/mounts
	TextfileDir   string // "" = textfile collector reads nothing
	Statfs        func(path string) (StatfsResult, error)
	StatfsTimeout time.Duration // a hung network mount must not stall a scrape; default 5s
	CPUGuest      bool          // also emit node_cpu_guest_seconds_total (off, as in Alloy's embedded exporter)

	// node_exporter defaults; empty means the default below.
	FSMountPointsExclude string
	FSTypesExclude       string
	DiskDevicesExclude   string
}

const (
	userHZ     = 100 // node_exporter (procfs) assumes USER_HZ = 100
	sectorSize = 512 // /proc/diskstats always counts 512-byte sectors

	defaultMountPointsExclude = `^/(dev|proc|run/credentials/.+|sys|var/lib/docker/.+|var/lib/containers/storage/.+)($|/)`
	defaultFSTypesExclude     = `^(autofs|binfmt_misc|bpf|cgroup2?|configfs|debugfs|devpts|devtmpfs|fusectl|hugetlbfs|iso9660|mqueue|nsfs|overlay|proc|procfs|pstore|rpc_pipefs|securityfs|selinuxfs|squashfs|erofs|sysfs|tracefs)$`
	defaultDiskDevicesExclude = `^(z?ram|loop|fd|(h|s|v|xv)d[a-z]|nvme\d+n\d+p)\d+$`
)

// Collector produces samples. Name is the node_exporter collector name it mirrors.
type Collector struct {
	Name string
	Run  func(o *Options) ([]metric.Sample, error)
}

// All lists every collector in a fixed order.
var All = []Collector{
	{"cpu", CPU},
	{"loadavg", LoadAvg},
	{"meminfo", MemInfo},
	{"filesystem", Filesystem},
	{"netdev", NetDev},
	{"diskstats", DiskStats},
	{"stat", Stat},
	{"textfile", Textfile},
}

// Lookup returns the named collectors, in the order of All.
func Lookup(names []string) ([]Collector, error) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []Collector
	for _, c := range All {
		if want[c.Name] {
			out = append(out, c)
			delete(want, c.Name)
		}
	}
	if len(want) > 0 {
		var unknown []string
		for n := range want {
			unknown = append(unknown, n)
		}
		sort.Strings(unknown)
		return nil, fmt.Errorf("unknown collectors: %s", strings.Join(unknown, ", "))
	}
	return out, nil
}

func (o *Options) proc(parts ...string) string {
	root := o.ProcRoot
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

func readLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines, sc.Err()
}

func parseFloat(s string) (float64, bool) {
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

// CPU mirrors node_exporter's cpu collector: node_cpu_seconds_total{cpu,mode} from /proc/stat.
func CPU(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("stat"))
	if err != nil {
		return nil, err
	}
	modes := []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"}
	var out []metric.Sample
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.HasPrefix(f[0], "cpu") || f[0] == "cpu" {
			continue
		}
		cpu := strings.TrimPrefix(f[0], "cpu")
		if _, err := strconv.Atoi(cpu); err != nil {
			continue
		}
		for i, m := range modes {
			if i+1 >= len(f) {
				break
			}
			if v, ok := parseFloat(f[i+1]); ok {
				out = append(out, metric.New("node_cpu_seconds_total", v/userHZ, "cpu", cpu, "mode", m))
			}
		}
		for i, m := range []string{"user", "nice"} { // guest time, node_cpu_guest_seconds_total
			if o.CPUGuest && 9+i < len(f) {
				if v, ok := parseFloat(f[9+i]); ok {
					out = append(out, metric.New("node_cpu_guest_seconds_total", v/userHZ, "cpu", cpu, "mode", m))
				}
			}
		}
	}
	return out, nil
}

// LoadAvg mirrors node_exporter's loadavg collector: node_load1, node_load5, node_load15.
func LoadAvg(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("loadavg"))
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty loadavg")
	}
	f := strings.Fields(lines[0])
	if len(f) < 3 {
		return nil, fmt.Errorf("short loadavg line")
	}
	var out []metric.Sample
	for i, n := range []string{"node_load1", "node_load5", "node_load15"} {
		if v, ok := parseFloat(f[i]); ok {
			out = append(out, metric.New(n, v))
		}
	}
	return out, nil
}

var meminfoName = strings.NewReplacer("(", "_", ")", "")

// MemInfo mirrors node_exporter's meminfo collector: node_memory_<Field>_bytes (kB fields, x1024) and
// node_memory_<Field> (unitless fields such as HugePages_Total).
func MemInfo(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("meminfo"))
	if err != nil {
		return nil, err
	}
	var out []metric.Sample
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		key := meminfoName.Replace(strings.TrimSuffix(f[0], ":"))
		v, ok := parseFloat(f[1])
		if !ok {
			continue
		}
		name := "node_memory_" + key
		if len(f) == 3 && f[2] == "kB" {
			v *= 1024
			name += "_bytes"
		}
		out = append(out, metric.New(name, v))
	}
	return out, nil
}

// NetDev mirrors node_exporter's netdev collector: node_network_{receive,transmit}_<field>_total{device}.
func NetDev(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("net", "dev"))
	if err != nil {
		return nil, err
	}
	rx := []string{"bytes", "packets", "errs", "drop", "fifo", "frame", "compressed", "multicast"}
	tx := []string{"bytes", "packets", "errs", "drop", "fifo", "colls", "carrier", "compressed"}
	var out []metric.Sample
	for _, l := range lines {
		i := strings.LastIndex(l, ":")
		if i < 0 {
			continue
		}
		dev := strings.TrimSpace(l[:i])
		f := strings.Fields(l[i+1:])
		if len(f) < 16 {
			continue
		}
		for j, n := range rx {
			if v, ok := parseFloat(f[j]); ok {
				out = append(out, metric.New("node_network_receive_"+n+"_total", v, "device", dev))
			}
		}
		for j, n := range tx {
			if v, ok := parseFloat(f[8+j]); ok {
				out = append(out, metric.New("node_network_transmit_"+n+"_total", v, "device", dev))
			}
		}
	}
	return out, nil
}

// DiskStats mirrors node_exporter's diskstats collector (the counters of /proc/diskstats) with its default
// device exclusion (partitions, loop, ram and floppy devices).
func DiskStats(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("diskstats"))
	if err != nil {
		return nil, err
	}
	exclude, err := regexp.Compile(orDefault(o.DiskDevicesExclude, defaultDiskDevicesExclude))
	if err != nil {
		return nil, err
	}
	type field struct {
		name  string
		scale float64
	}
	// index into the fields after major, minor, name
	fields := []field{
		{"node_disk_reads_completed_total", 1},
		{"node_disk_reads_merged_total", 1},
		{"node_disk_read_bytes_total", sectorSize},
		{"node_disk_read_time_seconds_total", 0.001},
		{"node_disk_writes_completed_total", 1},
		{"node_disk_writes_merged_total", 1},
		{"node_disk_written_bytes_total", sectorSize},
		{"node_disk_write_time_seconds_total", 0.001},
		{"node_disk_io_now", 1},
		{"node_disk_io_time_seconds_total", 0.001},
		{"node_disk_io_time_weighted_seconds_total", 0.001},
		{"node_disk_discards_completed_total", 1},
		{"node_disk_discards_merged_total", 1},
		{"node_disk_discarded_sectors_total", 1},
		{"node_disk_discard_time_seconds_total", 0.001},
		{"node_disk_flush_requests_total", 1},
		{"node_disk_flush_requests_time_seconds_total", 0.001},
	}
	var out []metric.Sample
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 14 {
			continue
		}
		dev := f[2]
		if exclude.MatchString(dev) {
			continue
		}
		for i, fd := range fields {
			if 3+i >= len(f) {
				break
			}
			if v, ok := parseFloat(f[3+i]); ok {
				out = append(out, metric.New(fd.name, v*fd.scale, "device", dev))
			}
		}
	}
	return out, nil
}

// Stat mirrors node_exporter's stat collector: boot time, context switches, forks, interrupts, procs.
func Stat(o *Options) ([]metric.Sample, error) {
	lines, err := readLines(o.proc("stat"))
	if err != nil {
		return nil, err
	}
	names := map[string]string{
		"btime": "node_boot_time_seconds", "ctxt": "node_context_switches_total", "processes": "node_forks_total",
		"intr": "node_intr_total", "procs_running": "node_procs_running", "procs_blocked": "node_procs_blocked",
	}
	var out []metric.Sample
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		if n, ok := names[f[0]]; ok {
			if v, ok := parseFloat(f[1]); ok {
				out = append(out, metric.New(n, v))
			}
		}
	}
	return out, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
