package collect

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kucats/tinyalloy/internal/metric"
)

func opts() *Options {
	return &Options{ProcRoot: "testdata/proc", TextfileDir: "testdata/textfile",
		Statfs: func(p string) (StatfsResult, error) {
			switch p {
			case "/mnt/nfs":
				time.Sleep(time.Second) // a hung network mount
				return StatfsResult{}, nil
			case "/srv/data files":
				return StatfsResult{Blocks: 100, Bfree: 40, Bavail: 30, Files: 50, Ffree: 20, Bsize: 4096}, nil
			}
			return StatfsResult{Blocks: 1000, Bfree: 600, Bavail: 550, Files: 500, Ffree: 400, Bsize: 4096}, nil
		}, StatfsTimeout: 100 * time.Millisecond}
}

func index(t *testing.T, s []metric.Sample) map[string]float64 {
	t.Helper()
	m := map[string]float64{}
	for _, x := range s {
		k := x.Key()
		if _, dup := m[k]; dup {
			t.Fatalf("duplicate series %s", k)
		}
		m[k] = x.Value
	}
	return m
}

func want(t *testing.T, got map[string]float64, key string, v float64) {
	t.Helper()
	g, ok := got[key]
	if !ok {
		t.Fatalf("missing %s", key)
	}
	if g != v {
		t.Fatalf("%s = %v, want %v", key, g, v)
	}
}

func TestCPU(t *testing.T) {
	plain, _ := CPU(opts())
	if len(plain) != 2*8 {
		t.Fatalf("guest series must be opt-in: %d samples", len(plain))
	}
	o := opts()
	o.CPUGuest = true
	s, err := CPU(o)
	if err != nil {
		t.Fatal(err)
	}
	m := index(t, s)
	want(t, m, `node_cpu_seconds_total{cpu="0",mode="idle"}`, 113117.18)
	want(t, m, `node_cpu_seconds_total{cpu="1",mode="iowait"}`, 26.14)
	want(t, m, `node_cpu_seconds_total{cpu="0",mode="steal"}`, 0.05)
	want(t, m, `node_cpu_guest_seconds_total{cpu="0",mode="nice"}`, 0.01)
	if _, ok := m[`node_cpu_seconds_total{cpu="",mode="idle"}`]; ok {
		t.Fatal("the aggregate cpu line must not become a series")
	}
	if n := len(s); n != 2*8+2*2 {
		t.Fatalf("%d samples, want 20", n)
	}
}

func TestLoadMemStat(t *testing.T) {
	l, _ := LoadAvg(opts())
	m := index(t, l)
	want(t, m, "node_load1", 0.2)
	want(t, m, "node_load15", 0.12)
	mi, _ := MemInfo(opts())
	m = index(t, mi)
	want(t, m, "node_memory_MemAvailable_bytes", 1555312*1024)
	want(t, m, "node_memory_SwapTotal_bytes", 1572860*1024)
	want(t, m, "node_memory_Active_anon_bytes", 101452*1024)
	want(t, m, "node_memory_HugePages_Total", 0)
	st, _ := Stat(opts())
	m = index(t, st)
	want(t, m, "node_boot_time_seconds", 1062191376)
	want(t, m, "node_context_switches_total", 1990473)
	want(t, m, "node_intr_total", 114930548)
}

func TestNetDev(t *testing.T) {
	s, _ := NetDev(opts())
	m := index(t, s)
	want(t, m, `node_network_receive_bytes_total{device="eth0"}`, 9876543210)
	want(t, m, `node_network_receive_errs_total{device="eth0"}`, 1)
	want(t, m, `node_network_receive_drop_total{device="eth0"}`, 2)
	want(t, m, `node_network_receive_multicast_total{device="eth0"}`, 7)
	want(t, m, `node_network_transmit_bytes_total{device="eth0"}`, 1234567890)
	want(t, m, `node_network_transmit_drop_total{device="eth0"}`, 4)
	want(t, m, `node_network_transmit_bytes_total{device="lo"}`, 123456) // lo is reported, as by node_exporter
}

func TestDiskStats(t *testing.T) {
	s, _ := DiskStats(opts())
	m := index(t, s)
	want(t, m, `node_disk_read_bytes_total{device="vda"}`, 9327762*512)
	want(t, m, `node_disk_written_bytes_total{device="vda"}`, 32139922*512)
	want(t, m, `node_disk_io_time_seconds_total{device="vda"}`, 1206.316)
	want(t, m, `node_disk_flush_requests_total{device="vda"}`, 51234)
	want(t, m, `node_disk_read_bytes_total{device="sr0"}`, 1392*512) // whole devices stay, like node_exporter
	for k := range m {
		if strings.Contains(k, `"vda1"`) || strings.Contains(k, `"loop0"`) {
			t.Fatalf("partitions and loop devices are excluded by default: %s", k)
		}
	}
}

func TestFilesystem(t *testing.T) {
	s, err := Filesystem(opts())
	if err != nil {
		t.Fatal(err)
	}
	m := index(t, s)
	root := `{device="/dev/vda1",fstype="ext4",mountpoint="/"}`
	want(t, m, "node_filesystem_size_bytes"+root, 1000*4096)
	want(t, m, "node_filesystem_free_bytes"+root, 600*4096)
	want(t, m, "node_filesystem_avail_bytes"+root, 550*4096)
	want(t, m, "node_filesystem_files"+root, 500)
	want(t, m, "node_filesystem_files_free"+root, 400)
	want(t, m, "node_filesystem_readonly"+root, 0)
	data := `{device="/dev/vdb1",fstype="xfs",mountpoint="/srv/data files"}` // \040 decoded
	want(t, m, "node_filesystem_readonly"+data, 1)
	want(t, m, "node_filesystem_size_bytes"+data, 100*4096)
	want(t, m, "node_filesystem_size_bytes"+`{device="tmpfs",fstype="tmpfs",mountpoint="/run"}`, 1000*4096) // tmpfs kept by default
	nfs := `{device="nfs.example:/export",fstype="nfs4",mountpoint="/mnt/nfs"}`
	want(t, m, "node_filesystem_device_error"+nfs, 1)
	if _, ok := m["node_filesystem_size_bytes"+nfs]; ok {
		t.Fatal("a timed-out mount must not report sizes")
	}
	for k := range m {
		for _, bad := range []string{`mountpoint="/proc"`, `mountpoint="/sys"`, `mountpoint="/dev"`} {
			if strings.Contains(k, bad) {
				t.Fatalf("excluded mount reported: %s", k)
			}
		}
	}
}

func TestFilesystemStatfsError(t *testing.T) {
	o := opts()
	o.Statfs = func(string) (StatfsResult, error) { return StatfsResult{}, errors.New("EACCES") }
	s, _ := Filesystem(o)
	m := index(t, s)
	want(t, m, `node_filesystem_device_error{device="/dev/vda1",fstype="ext4",mountpoint="/"}`, 1)
}

func TestTextfile(t *testing.T) {
	s, err := Textfile(opts())
	if err != nil {
		t.Fatal(err)
	}
	m := index(t, s)
	want(t, m, `app_jobs_ok{job_kind="nightly",note="a \"quoted\" value"}`, 1)
	want(t, m, "app_last_run_timestamp_seconds", 1.7e9)
	if len(s) != 2 {
		t.Fatalf("%d samples, want 2 (comments and bad lines skipped)", len(s))
	}
	o := opts()
	o.TextfileDir = "testdata/does-not-exist"
	if s, err := Textfile(o); err != nil || len(s) != 0 {
		t.Fatalf("a missing directory is empty, not an error: %v %v", s, err)
	}
}

func TestParseTextLine(t *testing.T) {
	for _, bad := range []string{"", "# c", "1abc 1", "x{a=1} 2", "x{a=\"1\" 2", "x NaNx"} {
		if _, ok := ParseTextLine(bad); ok {
			t.Fatalf("parsed %q", bad)
		}
	}
	s, ok := ParseTextLine(`x{a="1",b="new\nline"} +Inf`)
	if !ok || s.Get("b") != "new\nline" || s.Value <= 1e308 {
		t.Fatalf("got %+v %v", s, ok)
	}
}

func TestLookup(t *testing.T) {
	c, err := Lookup([]string{"textfile", "cpu"})
	if err != nil || len(c) != 2 || c[0].Name != "cpu" {
		t.Fatalf("%v %v", c, err)
	}
	if _, err := Lookup([]string{"cpu", "nope"}); err == nil {
		t.Fatal("unknown collector accepted")
	}
}

func TestHungMountDoesNotLeakGoroutines(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	o := opts()
	o.Statfs = func(p string) (StatfsResult, error) {
		if p == "/mnt/nfs" {
			<-block // hangs until the test ends
		}
		return StatfsResult{Blocks: 1, Bsize: 1}, nil
	}
	o.StatfsTimeout = 20 * time.Millisecond
	Filesystem(o) // first scrape starts the one goroutine that hangs
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		s, _ := Filesystem(o)
		m := index(t, s)
		want(t, m, `node_filesystem_device_error{device="nfs.example:/export",fstype="nfs4",mountpoint="/mnt/nfs"}`, 1)
	}
	time.Sleep(10 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+1 {
		t.Fatalf("goroutines grew from %d to %d over 20 scrapes", before, after)
	}
}
