// Package remotewrite sends samples with the Prometheus remote write 1.0 protocol: a protobuf WriteRequest,
// snappy block compressed, POSTed with basic auth. It keeps a FIFO queue in memory, bounded by sample age and
// count, sends oldest first, retries 5xx/429/network errors with exponential backoff and drops a batch the
// receiver rejects with another 4xx (retrying it would never succeed).
package remotewrite

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/golang/snappy"

	"github.com/kucats/tinyalloy/internal/metric"
)

// Config controls the endpoint and queue.
type Config struct {
	URL               string            `json:"url"`
	Username          string            `json:"username"`
	PasswordFile      string            `json:"password_file"` // re-read on every send, so a rotated secret is picked up
	Timeout           time.Duration     `json:"-"`
	MaxSamplesPerSend int               `json:"max_samples_per_send"`
	MaxSampleAge      time.Duration     `json:"-"`
	MaxQueuedSamples  int               `json:"max_queued_samples"`
	MinBackoff        time.Duration     `json:"-"`
	MaxBackoff        time.Duration     `json:"-"`
	UserAgent         string            `json:"user_agent"`
	Headers           map[string]string `json:"headers"`
}

type timed struct {
	s   metric.Sample
	ts  int64 // ms
	seq uint64
}

// Stats counts what happened since start.
type Stats struct {
	Sent, DroppedAge, DroppedFull, DroppedRejected int64
	LastError                                      string
	LastSuccess                                    time.Time
}

// Sender owns the queue. Enqueue never blocks; Flush sends what it can.
type Sender struct {
	cfg     Config
	client  *http.Client
	mu      sync.Mutex
	queue   []timed
	stats   Stats
	backoff time.Duration
	nextTry time.Time
	seq     uint64
	now     func() time.Time
}

// New validates cfg and fills defaults.
func New(cfg Config) (*Sender, error) {
	if !strings.HasPrefix(cfg.URL, "https://") && !strings.HasPrefix(cfg.URL, "http://") {
		return nil, fmt.Errorf("remote_write.url must be http(s)")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.MaxSamplesPerSend <= 0 {
		cfg.MaxSamplesPerSend = 500
	}
	if cfg.MaxSampleAge <= 0 {
		cfg.MaxSampleAge = 2 * time.Hour
	}
	if cfg.MaxQueuedSamples <= 0 {
		cfg.MaxQueuedSamples = 200000
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "tinyalloy"
	}
	return &Sender{cfg: cfg, client: &http.Client{Timeout: cfg.Timeout}, now: time.Now}, nil
}

// Enqueue adds one scrape (all samples share the timestamp). When the queue is full the oldest samples go.
func (s *Sender) Enqueue(samples []metric.Sample, at time.Time) {
	ts := at.UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range samples {
		s.seq++
		s.queue = append(s.queue, timed{x, ts, s.seq})
	}
	if over := len(s.queue) - s.cfg.MaxQueuedSamples; over > 0 {
		s.queue = append(s.queue[:0:0], s.queue[over:]...)
		s.stats.DroppedFull += int64(over)
	}
}

// Stats returns a copy of the counters and the queue length.
func (s *Sender) Stats() (Stats, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats, len(s.queue)
}

// Flush sends queued samples oldest first until the queue is empty, a send fails, or ctx ends.
func (s *Sender) Flush(ctx context.Context) error {
	for {
		s.mu.Lock()
		now := s.now()
		cut := now.Add(-s.cfg.MaxSampleAge).UnixMilli()
		i := 0
		for i < len(s.queue) && s.queue[i].ts < cut {
			i++
		}
		if i > 0 {
			s.queue = append(s.queue[:0:0], s.queue[i:]...)
			s.stats.DroppedAge += int64(i)
		}
		if len(s.queue) == 0 || now.Before(s.nextTry) {
			s.mu.Unlock()
			return nil
		}
		n := s.cfg.MaxSamplesPerSend
		if n > len(s.queue) {
			n = len(s.queue)
		}
		batch := append([]timed(nil), s.queue[:n]...)
		s.mu.Unlock()

		retry, err := s.send(ctx, batch)
		s.mu.Lock()
		switch {
		case err == nil || !retry:
			// sent, or rejected for good: remove the batch by sequence number (Enqueue may have trimmed the head
			// meanwhile when the queue was full)
			last, k := batch[len(batch)-1].seq, 0
			for k < len(s.queue) && s.queue[k].seq <= last {
				k++
			}
			s.queue = append(s.queue[:0:0], s.queue[k:]...)
			if err == nil {
				s.stats.Sent += int64(n)
				s.stats.LastSuccess = s.now()
				s.backoff = 0
			} else {
				s.stats.DroppedRejected += int64(n)
				s.stats.LastError = err.Error()
			}
			s.mu.Unlock()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		default:
			if s.backoff == 0 {
				s.backoff = s.cfg.MinBackoff
			} else {
				s.backoff = time.Duration(math.Min(float64(s.backoff*2), float64(s.cfg.MaxBackoff)))
			}
			s.nextTry = s.now().Add(s.backoff)
			s.stats.LastError = err.Error()
			s.mu.Unlock()
			return err
		}
	}
}

func (s *Sender) send(ctx context.Context, batch []timed) (retry bool, err error) {
	body := snappy.Encode(nil, Encode(batch))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "snappy")
	req.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")
	req.Header.Set("User-Agent", s.cfg.UserAgent)
	for k, v := range s.cfg.Headers {
		req.Header.Set(k, v)
	}
	if s.cfg.Username != "" || s.cfg.PasswordFile != "" {
		pw := ""
		if s.cfg.PasswordFile != "" {
			b, err := os.ReadFile(s.cfg.PasswordFile)
			if err != nil {
				return true, fmt.Errorf("password file: %w", err)
			}
			pw = strings.TrimSpace(string(b))
		}
		req.SetBasicAuth(s.cfg.Username, pw)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode/100 == 2 {
		return false, nil
	}
	err = fmt.Errorf("remote write: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	return resp.StatusCode/100 == 5 || resp.StatusCode == http.StatusTooManyRequests, err
}

// Encode builds the protobuf WriteRequest for a batch: one TimeSeries per distinct label set, its samples in
// time order, labels (with __name__) sorted by name.
func Encode(batch []timed) []byte {
	type series struct {
		labels  []metric.Label
		samples []timed
	}
	idx := map[string]int{}
	var all []*series
	for _, t := range batch {
		k := t.s.Key()
		i, ok := idx[k]
		if !ok {
			ls := append([]metric.Label{{Name: "__name__", Value: t.s.Name}}, t.s.Labels...)
			sort.Slice(ls, func(a, b int) bool { return ls[a].Name < ls[b].Name })
			i = len(all)
			idx[k] = i
			all = append(all, &series{labels: ls})
		}
		all[i].samples = append(all[i].samples, t)
	}
	var out []byte
	for _, se := range all {
		sort.SliceStable(se.samples, func(a, b int) bool { return se.samples[a].ts < se.samples[b].ts })
		var ts []byte
		for _, l := range se.labels {
			var lb []byte
			lb = appendString(lb, 1, l.Name)
			lb = appendString(lb, 2, l.Value)
			ts = appendBytes(ts, 1, lb)
		}
		for _, x := range se.samples {
			var sb []byte
			sb = appendTag(sb, 1, 1)
			sb = binary.LittleEndian.AppendUint64(sb, math.Float64bits(x.s.Value))
			sb = appendTag(sb, 2, 0)
			sb = binary.AppendUvarint(sb, uint64(x.ts))
			ts = appendBytes(ts, 2, sb)
		}
		out = appendBytes(out, 1, ts)
	}
	return out
}

func appendTag(b []byte, field, wire int) []byte {
	return binary.AppendUvarint(b, uint64(field<<3|wire))
}

func appendBytes(b []byte, field int, v []byte) []byte {
	b = appendTag(b, field, 2)
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

func appendString(b []byte, field int, v string) []byte { return appendBytes(b, field, []byte(v)) }
