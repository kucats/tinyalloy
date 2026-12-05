package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kucats/tinyalloy/internal/collect"
	"github.com/kucats/tinyalloy/internal/filter"
)

func checkConfig(t *testing.T, path string) *config {
	t.Helper()
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect.Lookup(c.Collectors); err != nil {
		t.Fatal(err)
	}
	if _, err := filter.Compile(c.Config); err != nil {
		t.Fatal(err)
	}
	if c.RemoteWrite.URL == "" {
		t.Fatal("remote_write.url missing")
	}
	return c
}

func TestExampleConfig(t *testing.T) {
	c := checkConfig(t, "examples/config.json")
	if time.Duration(c.ScrapeInterval) != 15*time.Second || !c.Up || c.RemoteWrite.PasswordFile == "" {
		t.Fatalf("%+v", c)
	}
}

func TestReadmeConfigBlock(t *testing.T) {
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "## Configuration")
	j := strings.Index(s[i:], "```json\n")
	k := strings.Index(s[i+j+8:], "```")
	if i < 0 || j < 0 || k < 0 {
		t.Fatal("README has no JSON configuration block")
	}
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(s[i+j+8:i+j+8+k]), 0o600)
	c := checkConfig(t, p)
	if time.Duration(c.RemoteWrite.Timeout) != 30*time.Second || time.Duration(c.RemoteWrite.MaxSampleAge) != 2*time.Hour ||
		time.Duration(c.RemoteWrite.MinBackoff) != time.Second || time.Duration(c.RemoteWrite.MaxBackoff) != 30*time.Second ||
		c.RemoteWrite.MaxSamplesPerSend != 500 {
		t.Fatalf("durations/fields not parsed: %+v", c.RemoteWrite)
	}
}

func TestConfigErrors(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"unknown-key":  `{"colectors":["cpu"],"remote_write":{"url":"https://x"}}`,
		"bad-duration": `{"scrape_interval":15,"remote_write":{"url":"https://x"}}`,
		"too-fast":     `{"scrape_interval":"100ms","remote_write":{"url":"https://x"}}`,
	} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		if _, err := loadConfig(p); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
