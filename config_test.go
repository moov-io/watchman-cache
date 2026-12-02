package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// namedLocation returns the body of a "location <name> {...}" block.
func namedLocation(t *testing.T, conf, name string) string {
	t.Helper()
	start := strings.Index(conf, "location "+name+" {")
	if start < 0 {
		t.Fatalf("location %s not found in nginx.conf", name)
	}
	rest := conf[start:]
	end := strings.Index(rest, "\n        }")
	if end < 0 {
		t.Fatalf("end of location %s not found in nginx.conf", name)
	}
	return rest[:end]
}

func readNginxConf(t *testing.T) string {
	t.Helper()
	bs, err := os.ReadFile("docker/nginx-cache/nginx.conf")
	if err != nil {
		t.Fatal(err)
	}
	return string(bs)
}

// TestFollowRedirectCache checks the cache settings of @follow_redirect. The 200
// response from the second fetch is cached by this location, so it must have
// the same freshness and status header as the list locations.
func TestFollowRedirectCache(t *testing.T) {
	block := namedLocation(t, readNginxConf(t), "@follow_redirect")

	if !strings.Contains(block, "proxy_cache_valid 200 48h;") {
		t.Error("@follow_redirect must set proxy_cache_valid 200 48h")
	}
	if !strings.Contains(block, "add_header X-Cache-Status $upstream_cache_status always;") {
		t.Error("@follow_redirect must add the X-Cache-Status header")
	}
	// A 404 or 5xx rule here would cache an error as a list file.
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "proxy_cache_valid") && line != "proxy_cache_valid 200 48h;" {
			t.Errorf("unexpected cache rule in @follow_redirect: %s", line)
		}
	}
}

// TestCacheKeyHasNoHost checks that the Host header does not split the cache.
func TestCacheKeyHasNoHost(t *testing.T) {
	conf := readNginxConf(t)

	m := regexp.MustCompile(`(?m)^\s*proxy_cache_key\s+"([^"]*)";`).FindStringSubmatch(conf)
	if m == nil {
		t.Fatal("proxy_cache_key not found in nginx.conf")
	}
	if strings.Contains(m[1], "$host") || strings.Contains(m[1], "$http_host") {
		t.Errorf("proxy_cache_key must not include the host: %s", m[1])
	}
}
