// Package metric holds the sample type shared by collectors, filters and senders.
package metric

import (
	"sort"
	"strconv"
	"strings"
)

// Label is one name/value pair.
type Label struct {
	Name  string
	Value string
}

// Sample is one series value at one point in time. Labels never include __name__; Name carries it.
type Sample struct {
	Name   string
	Labels []Label
	Value  float64
}

// New builds a sample from name and alternating label name/value pairs.
func New(name string, value float64, kv ...string) Sample {
	s := Sample{Name: name, Value: value}
	for i := 0; i+1 < len(kv); i += 2 {
		s.Labels = append(s.Labels, Label{kv[i], kv[i+1]})
	}
	return s
}

// Get returns a label value ("" when absent).
func (s Sample) Get(name string) string {
	if name == "__name__" {
		return s.Name
	}
	for _, l := range s.Labels {
		if l.Name == name {
			return l.Value
		}
	}
	return ""
}

// Set replaces or adds a label.
func (s *Sample) Set(name, value string) {
	for i := range s.Labels {
		if s.Labels[i].Name == name {
			s.Labels[i].Value = value
			return
		}
	}
	s.Labels = append(s.Labels, Label{name, value})
}

// SortLabels orders labels by name (remote write requires sorted labels).
func (s *Sample) SortLabels() {
	sort.Slice(s.Labels, func(i, j int) bool { return s.Labels[i].Name < s.Labels[j].Name })
}

// Key is a stable identity string: name{a="x",b="y"} with labels sorted.
func (s Sample) Key() string {
	c := s
	c.Labels = append([]Label(nil), s.Labels...)
	c.SortLabels()
	var b strings.Builder
	b.WriteString(c.Name)
	if len(c.Labels) > 0 {
		b.WriteByte('{')
		for i, l := range c.Labels {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(l.Name)
			b.WriteString(`="`)
			b.WriteString(escape(l.Value))
			b.WriteByte('"')
		}
		b.WriteByte('}')
	}
	return b.String()
}

// Text renders the sample in the Prometheus text exposition format.
func (s Sample) Text() string {
	return s.Key() + " " + strconv.FormatFloat(s.Value, 'g', -1, 64)
}

func escape(v string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return r.Replace(v)
}
