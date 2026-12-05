package remotewrite

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"

	"github.com/kucats/tinyalloy/internal/metric"
)

// A tiny independent protobuf reader for WriteRequest, so the test does not trust Encode to decode itself.
type ts struct {
	labels  [][2]string
	samples [][2]float64
}

func fields(t *testing.T, b []byte, fn func(field, wire int, v []byte, n uint64)) {
	t.Helper()
	for len(b) > 0 {
		key, k := binary.Uvarint(b)
		if k <= 0 {
			t.Fatal("bad key")
		}
		b = b[k:]
		field, wire := int(key>>3), int(key&7)
		switch wire {
		case 0:
			v, k := binary.Uvarint(b)
			b = b[k:]
			fn(field, wire, nil, v)
		case 1:
			fn(field, wire, nil, binary.LittleEndian.Uint64(b[:8]))
			b = b[8:]
		case 2:
			l, k := binary.Uvarint(b)
			b = b[k:]
			fn(field, wire, b[:l], 0)
			b = b[l:]
		default:
			t.Fatalf("wire type %d", wire)
		}
	}
}

func decode(t *testing.T, b []byte) []ts {
	var out []ts
	fields(t, b, func(f, _ int, v []byte, _ uint64) {
		if f != 1 {
			t.Fatalf("WriteRequest field %d", f)
		}
		var s ts
		fields(t, v, func(f, _ int, v []byte, _ uint64) {
			switch f {
			case 1:
				var l [2]string
				fields(t, v, func(f, _ int, v []byte, _ uint64) { l[f-1] = string(v) })
				s.labels = append(s.labels, l)
			case 2:
				var x [2]float64
				fields(t, v, func(f, _ int, _ []byte, n uint64) {
					if f == 1 {
						x[0] = math.Float64frombits(n)
					} else {
						x[1] = float64(n)
					}
				})
				s.samples = append(s.samples, x)
			}
		})
		out = append(out, s)
	})
	return out
}

type recv struct {
	mu     sync.Mutex
	status []int
	bodies [][]ts
	auth   []string
}

func (r *recv) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Content-Encoding") != "snappy" || req.Header.Get("Content-Type") != "application/x-protobuf" ||
			req.Header.Get("X-Prometheus-Remote-Write-Version") != "0.1.0" {
			t.Errorf("headers %v", req.Header)
		}
		raw, _ := io.ReadAll(req.Body)
		pb, err := snappy.Decode(nil, raw)
		if err != nil {
			t.Errorf("snappy: %v", err)
		}
		u, p, _ := req.BasicAuth()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.auth = append(r.auth, u+":"+p)
		code := 200
		if len(r.status) > 0 {
			code, r.status = r.status[0], r.status[1:]
		}
		if code == 200 {
			r.bodies = append(r.bodies, decode(t, pb))
		}
		w.WriteHeader(code)
	}
}

func setup(t *testing.T, statuses ...int) (*recv, *Sender, string) {
	r := &recv{status: statuses}
	srv := httptest.NewServer(r.handler(t))
	t.Cleanup(srv.Close)
	pw := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(pw, []byte("secret-1\n"), 0o600)
	s, err := New(Config{URL: srv.URL, Username: "123", PasswordFile: pw, MaxSamplesPerSend: 3, MinBackoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return r, s, pw
}

func TestWireFormatAndAuth(t *testing.T) {
	r, s, pw := setup(t)
	at := time.Now().Truncate(time.Millisecond)
	s.Enqueue([]metric.Sample{metric.New("node_load1", 0.5, "job", "n", "instance", "h"), metric.New("up", 1, "job", "n")}, at)
	s.Enqueue([]metric.Sample{metric.New("node_load1", 0.75, "job", "n", "instance", "h")}, at.Add(15*time.Second))
	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.bodies) != 1 || len(r.bodies[0]) != 2 {
		t.Fatalf("bodies %+v", r.bodies)
	}
	load := r.bodies[0][0]
	if load.labels[0] != [2]string{"__name__", "node_load1"} || load.labels[1][0] != "instance" || load.labels[2][0] != "job" {
		t.Fatalf("labels must be sorted with __name__: %v", load.labels)
	}
	if len(load.samples) != 2 || load.samples[0] != [2]float64{0.5, float64(at.UnixMilli())} || load.samples[1][0] != 0.75 {
		t.Fatalf("samples %v", load.samples)
	}
	if r.auth[0] != "123:secret-1" {
		t.Fatalf("auth %v", r.auth)
	}
	os.WriteFile(pw, []byte("secret-2"), 0o600) // rotated: next send uses the new one
	s.Enqueue([]metric.Sample{metric.New("up", 1)}, at)
	s.Flush(context.Background())
	if r.auth[1] != "123:secret-2" {
		t.Fatalf("password file not re-read: %v", r.auth)
	}
}

func TestBatchingRetryAndReject(t *testing.T) {
	r, s, _ := setup(t, 503, 200, 400, 200)
	now := time.Now()
	var in []metric.Sample
	for i := 0; i < 7; i++ {
		in = append(in, metric.New("m", float64(i), "i", string(rune('a'+i))))
	}
	s.Enqueue(in, now)
	if err := s.Flush(context.Background()); err == nil {
		t.Fatal("503 must report an error and keep the batch")
	}
	if _, q := s.Stats(); q != 7 {
		t.Fatalf("queue %d after 503", q)
	}
	time.Sleep(5 * time.Millisecond)
	if err := s.Flush(context.Background()); err != nil { // 200 (3), 400 (3 dropped), 200 (1)
		t.Fatal(err)
	}
	st, q := s.Stats()
	if q != 0 || st.Sent != 4 || st.DroppedRejected != 3 {
		t.Fatalf("stats %+v queue %d", st, q)
	}
	if len(r.bodies) != 2 || r.bodies[0][0].samples[0][0] != 0 || r.bodies[1][0].samples[0][0] != 6 {
		t.Fatalf("FIFO order broken: %+v", r.bodies)
	}
}

func TestAgeAndSizeBounds(t *testing.T) {
	_, s, _ := setup(t)
	s.cfg.MaxSampleAge = time.Minute
	s.cfg.MaxQueuedSamples = 4
	old := time.Now().Add(-2 * time.Minute)
	s.Enqueue([]metric.Sample{metric.New("a", 1), metric.New("b", 1)}, old)
	s.Enqueue([]metric.Sample{metric.New("c", 1), metric.New("d", 1), metric.New("e", 1)}, time.Now())
	st, q := s.Stats()
	if q != 4 || st.DroppedFull != 1 {
		t.Fatalf("size bound: %+v %d", st, q)
	}
	s.nextTry = time.Now().Add(time.Hour) // hold sending: only the age sweep runs
	s.Flush(context.Background())
	st, q = s.Stats()
	if q != 3 || st.DroppedAge != 1 {
		t.Fatalf("age bound: %+v %d", st, q)
	}
}

func TestNewRejectsBadURL(t *testing.T) {
	if _, err := New(Config{URL: "ftp://x"}); err == nil {
		t.Fatal("accepted ftp")
	}
}
