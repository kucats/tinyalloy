package filter

import (
	"testing"

	"github.com/kucats/tinyalloy/internal/metric"
)

func TestApply(t *testing.T) {
	f, err := Compile(Config{
		Keep:   "up|node_cpu_seconds_total|node_network_receive_bytes_total",
		Drop:   []Drop{{Label: "mode", Regex: "user|system"}, {Label: "device", Regex: "lo|veth.*"}},
		Labels: map[string]string{"job": "node", "instance": "host-a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	in := []metric.Sample{
		metric.New("node_cpu_seconds_total", 1, "cpu", "0", "mode", "idle"),
		metric.New("node_cpu_seconds_total", 2, "cpu", "0", "mode", "user"),
		metric.New("node_cpu_seconds_total", 3, "cpu", "0", "mode", "userx"), // anchored: "user" must not match "userx"
		metric.New("node_network_receive_bytes_total", 4, "device", "lo"),
		metric.New("node_network_receive_bytes_total", 5, "device", "eth0"),
		metric.New("node_load1", 6),
		metric.New("up", 1, "instance", "old"),
	}
	got := map[string]float64{}
	for _, s := range f.Apply(in) {
		got[s.Key()] = s.Value
	}
	want := map[string]float64{
		`node_cpu_seconds_total{cpu="0",instance="host-a",job="node",mode="idle"}`:     1,
		`node_cpu_seconds_total{cpu="0",instance="host-a",job="node",mode="userx"}`:    3,
		`node_network_receive_bytes_total{device="eth0",instance="host-a",job="node"}`: 5,
		`up{instance="host-a",job="node"}`:                                             1,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("missing %s in %v", k, got)
		}
	}
	if in[0].Get("job") != "" {
		t.Fatal("Apply must not modify its input")
	}
}

func TestCompileErrors(t *testing.T) {
	for _, c := range []Config{{Keep: "("}, {Drop: []Drop{{Label: "", Regex: "x"}}}, {Drop: []Drop{{Label: "a", Regex: "["}}},
		{Labels: map[string]string{"__name__": "x"}}} {
		if _, err := Compile(c); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
}

func TestDuplicateSeriesKeptOnce(t *testing.T) {
	f, _ := Compile(Config{Labels: map[string]string{"instance": "h"}})
	out := f.Apply([]metric.Sample{
		metric.New("app_x", 1, "instance", "a"),
		metric.New("app_x", 2, "instance", "b"), // collapses to the same series once instance is overwritten
		metric.New("app_x", 3, "instance", "a"),
	})
	if len(out) != 1 || out[0].Value != 1 {
		t.Fatalf("got %v", out)
	}
}
