// tinyalloy is a small host-metrics agent: it reads Linux host metrics with node_exporter-compatible names and
// labels, filters and labels them, and ships them with Prometheus remote write. See README.md.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"sort"
	"syscall"
	"time"

	"github.com/kucats/tinyalloy/internal/collect"
	"github.com/kucats/tinyalloy/internal/filter"
	"github.com/kucats/tinyalloy/internal/metric"
	"github.com/kucats/tinyalloy/internal/remotewrite"
)

var version = "dev"

type duration time.Duration

func (d *duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("durations are strings like \"15s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = duration(v)
	return nil
}

type config struct {
	Collectors           []string `json:"collectors"`
	ScrapeInterval       duration `json:"scrape_interval"`
	ProcRoot             string   `json:"proc_root"`
	MountsFile           string   `json:"mounts_file"`
	TextfileDir          string   `json:"textfile_dir"`
	StatfsTimeout        duration `json:"statfs_timeout"`
	CPUGuest             bool     `json:"cpu_guest"`
	FSMountPointsExclude string   `json:"filesystem_mount_points_exclude"`
	FSTypesExclude       string   `json:"filesystem_fs_types_exclude"`
	DiskDevicesExclude   string   `json:"diskstats_devices_exclude"`
	Up                   bool     `json:"up_metric"`
	MemoryLimitMiB       int      `json:"memory_limit_mib"`
	StatsEvery           duration `json:"log_stats_every"`
	filter.Config
	RemoteWrite struct {
		remotewrite.Config
		Timeout      duration `json:"timeout"`
		MaxSampleAge duration `json:"max_sample_age"`
		MinBackoff   duration `json:"min_backoff"`
		MaxBackoff   duration `json:"max_backoff"`
	} `json:"remote_write"`
}

func loadConfig(path string) (*config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &config{ScrapeInterval: duration(15 * time.Second), Up: true, MemoryLimitMiB: 24, StatsEvery: duration(time.Hour)}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(c.Collectors) == 0 {
		c.Collectors = []string{"cpu", "loadavg", "meminfo", "filesystem", "netdev", "diskstats", "textfile"}
	}
	if time.Duration(c.ScrapeInterval) < time.Second {
		return nil, fmt.Errorf("scrape_interval must be at least 1s")
	}
	return c, nil
}

func main() {
	cfgPath := flag.String("config", "/etc/tinyalloy/config.json", "configuration file (JSON)")
	dryRun := flag.Bool("dry-run", false, "collect once, print the filtered series in text format, send nothing")
	once := flag.Bool("once", false, "collect and send once, then exit (non-zero if the send failed)")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println("tinyalloy", version)
		return
	}
	log.SetFlags(0)
	c, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if c.MemoryLimitMiB > 0 {
		debug.SetMemoryLimit(int64(c.MemoryLimitMiB) << 20)
	}
	cols, err := collect.Lookup(c.Collectors)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	flt, err := filter.Compile(c.Config)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	opts := &collect.Options{ProcRoot: c.ProcRoot, MountsFile: c.MountsFile, TextfileDir: c.TextfileDir,
		StatfsTimeout: time.Duration(c.StatfsTimeout), CPUGuest: c.CPUGuest, FSMountPointsExclude: c.FSMountPointsExclude,
		FSTypesExclude: c.FSTypesExclude, DiskDevicesExclude: c.DiskDevicesExclude}

	scrape := func() []metric.Sample {
		var all []metric.Sample
		for _, col := range cols {
			s, err := col.Run(opts)
			if err != nil {
				log.Printf("collector %s: %v", col.Name, err)
				continue
			}
			all = append(all, s...)
		}
		if c.Up {
			all = append(all, metric.New("up", 1))
		}
		return flt.Apply(all)
	}

	if *dryRun {
		out := scrape()
		lines := make([]string, len(out))
		for i, s := range out {
			lines[i] = s.Text()
		}
		sort.Strings(lines)
		for _, l := range lines {
			fmt.Println(l)
		}
		return
	}

	rwc := c.RemoteWrite.Config
	rwc.Timeout, rwc.MaxSampleAge = time.Duration(c.RemoteWrite.Timeout), time.Duration(c.RemoteWrite.MaxSampleAge)
	rwc.MinBackoff, rwc.MaxBackoff = time.Duration(c.RemoteWrite.MinBackoff), time.Duration(c.RemoteWrite.MaxBackoff)
	if rwc.UserAgent == "" {
		rwc.UserAgent = "tinyalloy/" + version
	}
	snd, err := remotewrite.New(rwc)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *once {
		snd.Enqueue(scrape(), time.Now())
		if err := snd.Flush(ctx); err != nil {
			log.Fatalf("send: %v", err)
		}
		return
	}

	interval := time.Duration(c.ScrapeInterval)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	lastStats := time.Now()
	log.Printf("tinyalloy %s: %d collectors every %s -> %s", version, len(cols), interval, rwc.URL)
	for {
		snd.Enqueue(scrape(), time.Now())
		fctx, cancel := context.WithTimeout(ctx, interval)
		if err := snd.Flush(fctx); err != nil && ctx.Err() == nil {
			log.Printf("send: %v", err)
		}
		cancel()
		if every := time.Duration(c.StatsEvery); every > 0 && time.Since(lastStats) >= every {
			st, q := snd.Stats()
			log.Printf("stats: sent=%d queued=%d dropped_age=%d dropped_full=%d dropped_rejected=%d last_success=%s",
				st.Sent, q, st.DroppedAge, st.DroppedFull, st.DroppedRejected, st.LastSuccess.Format(time.RFC3339))
			lastStats = time.Now()
		}
		select {
		case <-ctx.Done():
			// one last attempt for what is queued, bounded
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = snd.Flush(fctx)
			cancel()
			return
		case <-tick.C:
		}
	}
}
