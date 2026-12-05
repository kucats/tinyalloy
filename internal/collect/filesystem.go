package collect

import (
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kucats/tinyalloy/internal/metric"
)

// Filesystem mirrors node_exporter's filesystem collector: size, free, avail, files, files_free, readonly and
// device_error per mount, labelled device/fstype/mountpoint, with node_exporter's default mount point and
// filesystem type exclusions. statfs runs with a timeout so a hung network mount cannot stall the scrape; such
// a mount reports node_filesystem_device_error 1 and no sizes.
func Filesystem(o *Options) ([]metric.Sample, error) {
	mounts, err := o.mounts()
	if err != nil {
		return nil, err
	}
	mpEx, err := regexp.Compile(orDefault(o.FSMountPointsExclude, defaultMountPointsExclude))
	if err != nil {
		return nil, err
	}
	fsEx, err := regexp.Compile(orDefault(o.FSTypesExclude, defaultFSTypesExclude))
	if err != nil {
		return nil, err
	}
	statfs := o.Statfs
	if statfs == nil {
		statfs = sysStatfs
	}
	timeout := o.StatfsTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	seen := map[[3]string]bool{}
	var out []metric.Sample
	for _, m := range mounts {
		if mpEx.MatchString(m.mountpoint) || fsEx.MatchString(m.fstype) {
			continue
		}
		key := [3]string{m.device, m.mountpoint, m.fstype}
		if seen[key] {
			continue
		}
		seen[key] = true
		lbl := []string{"device", m.device, "fstype", m.fstype, "mountpoint", m.mountpoint}
		ro := 0.0
		for _, opt := range strings.Split(m.options, ",") {
			if opt == "ro" {
				ro = 1
			}
		}
		out = append(out, metric.New("node_filesystem_readonly", ro, lbl...))
		st, err := statfsWithTimeout(statfs, m.mountpoint, timeout)
		if err != nil {
			out = append(out, metric.New("node_filesystem_device_error", 1, lbl...))
			continue
		}
		out = append(out, metric.New("node_filesystem_device_error", 0, lbl...))
		bs := float64(st.Bsize)
		out = append(out,
			metric.New("node_filesystem_size_bytes", float64(st.Blocks)*bs, lbl...),
			metric.New("node_filesystem_free_bytes", float64(st.Bfree)*bs, lbl...),
			metric.New("node_filesystem_avail_bytes", float64(st.Bavail)*bs, lbl...),
			metric.New("node_filesystem_files", float64(st.Files), lbl...),
			metric.New("node_filesystem_files_free", float64(st.Ffree), lbl...),
		)
	}
	return out, nil
}

type mount struct{ device, mountpoint, fstype, options string }

func (o *Options) mounts() ([]mount, error) {
	paths := []string{o.MountsFile}
	if o.MountsFile == "" {
		paths = []string{o.proc("1", "mounts"), o.proc("self", "mounts")}
	}
	var lines []string
	var err error
	for _, p := range paths {
		if lines, err = readLines(p); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	var out []mount
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		out = append(out, mount{unescapeMount(f[0]), unescapeMount(f[1]), f[2], f[3]})
	}
	return out, nil
}

// unescapeMount decodes the octal escapes of /proc/mounts (\040 = space, \011 = tab, \012 = newline, \134 = \).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

var (
	errStatfsTimeout = errors.New("statfs timed out")
	errStatfsStuck   = errors.New("statfs still hanging from an earlier scrape")
	// Mount points whose statfs has not returned yet. A hung network mount blocks its goroutine for as long as
	// the kernel waits; later scrapes skip that mount instead of starting another goroutine, so the number of
	// threads stays bounded by the number of hung mounts.
	statfsInflight sync.Map
)

func statfsWithTimeout(fn func(string) (StatfsResult, error), path string, d time.Duration) (StatfsResult, error) {
	if _, busy := statfsInflight.LoadOrStore(path, struct{}{}); busy {
		return StatfsResult{}, errStatfsStuck
	}
	type res struct {
		st  StatfsResult
		err error
	}
	ch := make(chan res, 1)
	go func() {
		st, err := fn(path)
		statfsInflight.Delete(path)
		ch <- res{st, err}
	}()
	select {
	case r := <-ch:
		return r.st, r.err
	case <-time.After(d):
		return StatfsResult{}, errStatfsTimeout
	}
}

// Textfile mirrors node_exporter's textfile collector: every *.prom file in TextfileDir, in the Prometheus text
// format. Files are read in name order; a line that does not parse is skipped, a file that cannot be read is
// skipped. Timestamps in the files are ignored (node_exporter rejects them).
func Textfile(o *Options) ([]metric.Sample, error) {
	if o.TextfileDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(o.TextfileDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []metric.Sample
	for _, e := range entries { // os.ReadDir returns entries sorted by name
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".prom") {
			continue
		}
		lines, err := readLines(o.TextfileDir + "/" + e.Name())
		if err != nil {
			continue
		}
		for _, l := range lines {
			if s, ok := ParseTextLine(l); ok {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// ParseTextLine parses one sample line of the Prometheus text exposition format.
func ParseTextLine(line string) (metric.Sample, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' {
		return metric.Sample{}, false
	}
	i := strings.IndexAny(line, "{ \t")
	if i <= 0 {
		return metric.Sample{}, false
	}
	s := metric.Sample{Name: line[:i]}
	if !validName(s.Name) {
		return metric.Sample{}, false
	}
	rest := line[i:]
	if rest[0] == '{' {
		var ok bool
		if s.Labels, rest, ok = parseLabels(rest[1:]); !ok {
			return metric.Sample{}, false
		}
	}
	f := strings.Fields(rest)
	if len(f) < 1 {
		return metric.Sample{}, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return metric.Sample{}, false
	}
	s.Value = v
	return s, true
}

func parseLabels(s string) ([]metric.Label, string, bool) {
	var out []metric.Label
	for {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			return nil, "", false
		}
		if s[0] == '}' {
			return out, s[1:], true
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return nil, "", false
		}
		name := strings.TrimSpace(s[:eq])
		if !validName(name) {
			return nil, "", false
		}
		s = strings.TrimLeft(s[eq+1:], " \t")
		if s == "" || s[0] != '"' {
			return nil, "", false
		}
		var b strings.Builder
		j := 1
		for ; j < len(s); j++ {
			c := s[j]
			if c == '\\' && j+1 < len(s) {
				j++
				switch s[j] {
				case 'n':
					b.WriteByte('\n')
				default:
					b.WriteByte(s[j])
				}
				continue
			}
			if c == '"' {
				break
			}
			b.WriteByte(c)
		}
		if j >= len(s) {
			return nil, "", false
		}
		out = append(out, metric.Label{Name: name, Value: b.String()})
		s = s[j+1:]
	}
}

func validName(n string) bool {
	if n == "" {
		return false
	}
	for i, c := range n {
		if !(c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
