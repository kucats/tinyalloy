// Package filter is the small subset of Prometheus relabelling tinyalloy needs: keep metrics by name, drop
// samples whose label matches, then set fixed labels. Regexes are fully anchored, as in Prometheus relabel rules.
package filter

import (
	"fmt"
	"regexp"
	"sort"

	"github.com/kucats/tinyalloy/internal/metric"
)

// Drop removes every sample whose Label value fully matches Regex ("__name__" matches the metric name).
type Drop struct {
	Label string `json:"label"`
	Regex string `json:"regex"`
}

// Config is the user-facing filter configuration.
type Config struct {
	Keep   string            `json:"keep_metrics"` // "" keeps every metric
	Drop   []Drop            `json:"drop"`
	Labels map[string]string `json:"labels"` // set (overwrite) on every sample after dropping
}

type drop struct {
	label string
	re    *regexp.Regexp
}

// Filter is a compiled Config.
type Filter struct {
	keep   *regexp.Regexp
	drops  []drop
	labels []metric.Label
}

func anchored(re string) (*regexp.Regexp, error) { return regexp.Compile("^(?:" + re + ")$") }

// Compile validates and compiles c.
func Compile(c Config) (*Filter, error) {
	f := &Filter{}
	if c.Keep != "" {
		re, err := anchored(c.Keep)
		if err != nil {
			return nil, fmt.Errorf("keep_metrics: %w", err)
		}
		f.keep = re
	}
	for i, d := range c.Drop {
		if d.Label == "" {
			return nil, fmt.Errorf("drop[%d]: label is required", i)
		}
		re, err := anchored(d.Regex)
		if err != nil {
			return nil, fmt.Errorf("drop[%d]: %w", i, err)
		}
		f.drops = append(f.drops, drop{d.Label, re})
	}
	for k, v := range c.Labels {
		if k == "" || k == "__name__" {
			return nil, fmt.Errorf("labels: invalid label name %q", k)
		}
		f.labels = append(f.labels, metric.Label{Name: k, Value: v})
	}
	sort.Slice(f.labels, func(i, j int) bool { return f.labels[i].Name < f.labels[j].Name })
	return f, nil
}

// Apply returns the samples that survive, with the fixed labels set and labels sorted. A drop rule on a label a
// sample does not carry tests the empty string, as in Prometheus. A series that occurs twice (a repeated textfile
// line, or fixed labels collapsing two series) is kept once, first wins: a receiver rejects a request that
// carries the same series and timestamp twice, and with it the whole batch.
func (f *Filter) Apply(in []metric.Sample) []metric.Sample {
	out := in[:0:0]
	seen := map[string]bool{}
next:
	for _, s := range in {
		if f.keep != nil && !f.keep.MatchString(s.Name) {
			continue
		}
		for _, d := range f.drops {
			if d.re.MatchString(s.Get(d.label)) {
				continue next
			}
		}
		s.Labels = append([]metric.Label(nil), s.Labels...)
		for _, l := range f.labels {
			s.Set(l.Name, l.Value)
		}
		s.SortLabels()
		if k := s.Key(); seen[k] {
			continue
		} else {
			seen[k] = true
		}
		out = append(out, s)
	}
	return out
}
