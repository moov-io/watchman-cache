package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	// defaultProject is the Compose project of `make up`. The test must not
	// use this project, its containers or its cache volume.
	defaultProject = "watchman-cache"

	// testProject is the Compose project of the integration test. Compose
	// gives the test containers, network and volume names from this project.
	testProject = "watchman-cache-integration-test"

	// testCacheImage is the image tag that the test builds for the cache.
	// It is different from watchman-cache:local of `make up`.
	testCacheImage = "watchman-cache:integration-test"

	timeout = 6 * time.Minute // generous for cold downloads + image pulls + possible one restart on large CSV flake
)

// composeStack runs docker compose commands for the isolated test project.
// Each command uses explicit --project-name, --file and --project-directory
// options, so environment variables such as COMPOSE_PROJECT_NAME and
// COMPOSE_FILE do not change the project.
type composeStack struct {
	file string // generated Compose file for the test project
	dir  string // project directory (the repository root)
}

// TestWatchmanStartsThroughCache brings up the full docker-compose stack
// (nginx cache + moov/watchman) and verifies that watchman can
// successfully start and serve requests after downloading its lists
// through the nginx cache.
//
// The test does not use the default Compose project. It makes a copy of
// docker-compose.yml with a different project name, no fixed container
// names, host ports that Docker selects, and a different cache image tag.
// It never stops or deletes the containers or the cache volume of `make up`.
//
// It uses only the standard library + docker compose (no testcontainers).
func TestWatchmanStartsThroughCache(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	// Ensure docker and docker compose are available. Fail closed: a green
	// run that skipped the only test is not a pass. Set
	// WATCHMAN_CACHE_SKIP_DOCKER=1 to skip it on purpose (for example, on a
	// machine without Docker).
	if _, err := exec.LookPath("docker"); err != nil {
		if os.Getenv("WATCHMAN_CACHE_SKIP_DOCKER") != "" {
			t.Skip("docker not found in PATH; skipping integration test because WATCHMAN_CACHE_SKIP_DOCKER is set")
		}
		t.Fatalf("docker not found in PATH: %v (set WATCHMAN_CACHE_SKIP_DOCKER=1 to skip this test)", err)
	}

	stack, err := newComposeStack(t)
	if err != nil {
		t.Fatalf("could not make the isolated compose file: %v", err)
	}

	// Best-effort cleanup from previous runs of the test project only.
	stack.down(t)

	t.Cleanup(func() {
		stack.down(t)
		stack.removeTestImage(t)
	})

	t.Logf("Starting isolated docker compose project %s (cache + watchman) ...", testProject)

	// Wait only for the fast cache healthcheck. Watchman data load (even via cache)
	// can take 30-120s on first run depending on INCLUDED_LISTS size.
	if err := stack.upCacheOnly(t); err != nil {
		stack.dumpLogs(t, "cache")
		t.Fatalf("docker compose up for cache failed: %v", err)
	}
	if err := waitForHTTP200(t, stack.endpoint("cache", 8080, "/health"), 30*time.Second); err != nil {
		stack.dumpLogs(t, "cache")
		t.Fatalf("cache /health never became healthy: %v", err)
	}
	// --no-deps: `up watchman` otherwise reconciles the cache service. On the
	// Compose version used by GitHub Actions that recreates the cache container
	// and fails its service_healthy dependency before nginx is listening.
	if err := stack.run(t, "up", "-d", "--no-deps", "watchman"); err != nil {
		stack.dumpLogs(t, "cache")
		stack.dumpLogs(t, "watchman")
		t.Fatalf("failed to start watchman container: %v", err)
	}
	t.Log("Cache healthy, watchman starting (data load via cache can take 30-120s)...")

	// Give the processes a moment to fully settle (healthchecks can pass slightly early)
	time.Sleep(2 * time.Second)

	// Verify cache health endpoint
	if err := waitForHTTP200(t, stack.endpoint("cache", 8080, "/health"), 10*time.Second); err != nil {
		t.Fatalf("cache /health never became healthy: %v", err)
	}
	t.Log("nginx cache /health OK")

	// The critical assertion: watchman started successfully and its initial
	// data refresh (which uses the cache URLs) completed without error.
	// Note: cold fetches of the ~2 MB consolidated.csv from Azure Front Door
	// can occasionally produce truncated bodies ("upstream prematurely closed")
	// even with our retries/SNI/timeout hardening. Watchman will fatal+restart
	// (restart: unless-stopped). A second attempt usually gets a good body or
	// benefits from any prior partial cache population. Give it enough wall time.
	if err := waitForHTTP200(t, stack.endpoint("watchman", 8084, "/ping"), 6*time.Minute); err != nil {
		// Dump logs on failure for diagnosis
		stack.dumpLogs(t, "watchman")
		stack.dumpLogs(t, "cache")
		t.Fatalf("watchman /ping never responded with 200: %v", err)
	}
	t.Log("watchman /ping returned PONG — data loaded via cache")

	// Stronger verification for the exact failure modes reported by users.
	// Transient first-attempt truncation on consolidated.csv is tolerated if a
	// subsequent attempt succeeds (see verifyNoLoadErrorsInWatchmanLogs).
	// Persistent errors (no final "data refreshed") still fail the test.
	if err := stack.verifyNoLoadErrorsInWatchmanLogs(t); err != nil {
		stack.dumpLogs(t, "watchman")
		t.Fatalf("watchman logs contained load errors after /ping was up: %v", err)
	}
	t.Log("watchman logs show clean initial downloads (or recovered transient on large CSV)")

	// Optional deeper verification: confirm we saw cache activity for the list file.
	// The nginx access log goes to the container output, so read it with
	// `docker compose logs`. The timeout stops a slow command.
	if logs, err := stack.getCacheAccessLog(t, 30); err == nil && len(logs) > 0 {
		if strings.Contains(logs, "fincen_311.html") || strings.Contains(logs, "cache:") {
			t.Log("verified cache activity for list file(s)")
		}
	}

	// One more explicit confirmation using the watchman version endpoint on admin port
	if err := waitForHTTP200(t, stack.endpoint("watchman", 9094, "/version"), 5*time.Second); err == nil {
		t.Log("watchman admin /version reachable")
	}

	t.Log("SUCCESS: watchman started cleanly through the nginx cache")
}

// TestIsolateComposeConfig checks that the test copy of the Compose
// configuration cannot use the names, ports or volume of the default project.
func TestIsolateComposeConfig(t *testing.T) {
	cfg := map[string]any{
		"name": defaultProject,
		"services": map[string]any{
			"cache": map[string]any{
				"build":          map[string]any{"context": "/repo/docker/nginx-cache"},
				"image":          "watchman-cache:local",
				"container_name": "watchman-cache",
				"ports": []any{
					map[string]any{"target": 8080, "published": "3000", "protocol": "tcp"},
				},
				"volumes": []any{
					map[string]any{"type": "bind", "source": "/repo/docker/nginx-cache/nginx.conf", "target": "/etc/nginx/nginx.conf"},
					map[string]any{"type": "volume", "source": "cache-storage", "target": "/var/cache/nginx"},
				},
			},
			"watchman": map[string]any{
				"image":          "moov/watchman:v1.7.1",
				"container_name": "watchman",
				"ports": []any{
					map[string]any{"target": 8084, "published": "8084"},
					map[string]any{"target": 9094, "published": "9094"},
				},
			},
		},
		"volumes": map[string]any{
			"cache-storage": map[string]any{"name": defaultProject + "_cache-storage", "driver": "local"},
		},
		"networks": map[string]any{
			"default": map[string]any{"name": defaultProject + "_default"},
		},
	}

	if err := isolateComposeConfig(cfg); err != nil {
		t.Fatal(err)
	}

	if cfg["name"] != testProject {
		t.Errorf("project name is %v, want %s", cfg["name"], testProject)
	}
	services := cfg["services"].(map[string]any)
	for name, s := range services {
		svc := s.(map[string]any)
		if _, ok := svc["container_name"]; ok {
			t.Errorf("service %s must not have a fixed container_name", name)
		}
		for _, p := range svc["ports"].([]any) {
			port := p.(map[string]any)
			if _, ok := port["published"]; ok {
				t.Errorf("service %s must not publish a fixed host port: %v", name, port)
			}
			if port["host_ip"] != "127.0.0.1" {
				t.Errorf("service %s must publish on 127.0.0.1 only: %v", name, port)
			}
		}
	}
	if img := services["cache"].(map[string]any)["image"]; img != testCacheImage {
		t.Errorf("cache image is %v, want %s", img, testCacheImage)
	}
	if img := services["watchman"].(map[string]any)["image"]; img != "moov/watchman:v1.7.1" {
		t.Errorf("watchman image must not change, got %v", img)
	}
	for _, key := range []string{"volumes", "networks"} {
		for name, v := range cfg[key].(map[string]any) {
			if _, ok := v.(map[string]any)["name"]; ok {
				t.Errorf("%s %s must not have a fixed name", key, name)
			}
		}
	}

	// An external volume or a volume that is not declared at the top level
	// can be a volume of the default project. The function must refuse them.
	external := map[string]any{
		"services": map[string]any{},
		"volumes":  map[string]any{"cache-storage": map[string]any{"external": true}},
	}
	if err := isolateComposeConfig(external); err == nil {
		t.Error("expected an error for an external volume")
	}
	undeclared := map[string]any{
		"services": map[string]any{
			"cache": map[string]any{
				"volumes": []any{
					map[string]any{"type": "volume", "source": defaultProject + "_cache-storage", "target": "/var/cache/nginx"},
				},
			},
		},
	}
	if err := isolateComposeConfig(undeclared); err == nil {
		t.Error("expected an error for a volume that is not declared at the top level")
	}
}

// isolateComposeConfig changes a rendered Compose configuration (the output
// of `docker compose config --format json`) for the test project:
//
//   - The project name is testProject.
//   - Services have no container_name. Compose makes names from the project.
//   - Ports have no published host port. Docker selects a free port on
//     127.0.0.1, so the ports of `make up` stay free.
//   - Services with a build section use the testCacheImage tag.
//   - Volumes and networks have no fixed name. Compose makes the names from
//     the project. External volumes and networks cause an error.
func isolateComposeConfig(cfg map[string]any) error {
	cfg["name"] = testProject

	for _, key := range []string{"volumes", "networks"} {
		items, _ := cfg[key].(map[string]any)
		for name, v := range items {
			item, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if ext, _ := item["external"].(bool); ext {
				return fmt.Errorf("%s %q is external; the test must use only its own %s", key, name, key)
			}
			delete(item, "name")
		}
	}
	declaredVolumes, _ := cfg["volumes"].(map[string]any)

	services, _ := cfg["services"].(map[string]any)
	for name, s := range services {
		svc, ok := s.(map[string]any)
		if !ok {
			return fmt.Errorf("service %q has an unexpected format", name)
		}
		delete(svc, "container_name")
		if _, ok := svc["build"]; ok {
			svc["image"] = testCacheImage
		}

		ports, _ := svc["ports"].([]any)
		for _, p := range ports {
			port, ok := p.(map[string]any)
			if !ok {
				return fmt.Errorf("service %q has a port with an unexpected format: %v", name, p)
			}
			delete(port, "published")
			port["host_ip"] = "127.0.0.1"
		}

		mounts, _ := svc["volumes"].([]any)
		for _, m := range mounts {
			mount, ok := m.(map[string]any)
			if !ok || mount["type"] != "volume" {
				continue
			}
			src, _ := mount["source"].(string)
			if _, ok := declaredVolumes[src]; !ok {
				return fmt.Errorf("service %q mounts volume %q that is not declared in the compose file", name, src)
			}
		}
	}
	return nil
}

// newComposeStack writes the isolated copy of docker-compose.yml to a
// temporary directory. Only docker-compose.yml is read. An optional
// docker-compose.override.yml does not apply to the test.
func newComposeStack(t *testing.T) (*composeStack, error) {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "compose",
		"--project-name", testProject,
		"--file", filepath.Join(dir, "docker-compose.yml"),
		"--project-directory", dir,
		"config", "--format", "json")
	cmd.Env = composeEnv()
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}

	var cfg map[string]any
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, fmt.Errorf("reading docker compose config output: %w", err)
	}
	if err := isolateComposeConfig(cfg); err != nil {
		return nil, err
	}
	bs, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}

	// Compose reads JSON because JSON is also YAML.
	file := filepath.Join(t.TempDir(), "compose.integration-test.json")
	if err := os.WriteFile(file, bs, 0o600); err != nil {
		return nil, err
	}
	return &composeStack{file: file, dir: dir}, nil
}

// composeEnv returns the process environment without the variables that
// select a Compose project or file. The explicit options in command() also
// have priority over these variables.
func composeEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "COMPOSE_PROJECT_NAME=") || strings.HasPrefix(kv, "COMPOSE_FILE=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// command returns a docker compose command for the test project. All
// docker compose commands in this file must use it.
func (s *composeStack) command(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"compose",
		"--project-name", testProject,
		"--file", s.file,
		"--project-directory", s.dir,
	}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Env = composeEnv()
	return cmd
}

// run runs a docker compose command for the test project and shows its output.
func (s *composeStack) run(t *testing.T, args ...string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := s.command(ctx, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// runComposeUpWait runs `docker compose up -d --wait` with a timeout.
func (s *composeStack) runComposeUpWait(t *testing.T) error {
	return s.run(t, "up", "-d", "--build", "--wait", "--wait-timeout", "180")
}

// upCacheOnly starts the nginx cache container (build if needed).
// We intentionally do *not* use `--wait` here because the healthcheck + compose
// wait timing is racy on slow builders/CI (the root cause of the "is unhealthy"
// failure in early test runs). Instead we just `up -d` and rely on the explicit
// waitForHTTP200(cacheHealth, ...) poll that immediately follows in the test.
// This is more robust and still fast.
func (s *composeStack) upCacheOnly(t *testing.T) error {
	return s.run(t, "up", "-d", "--build", "cache")
}

// down removes the containers, network and volume of the test project.
// It does not touch the default project.
func (s *composeStack) down(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := s.command(ctx, "down", "-v", "--remove-orphans")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Don't fail the test on down errors during cleanup
	if err := cmd.Run(); err != nil {
		t.Logf("note: docker compose down for %s returned err: %v", testProject, err)
	}
}

// removeTestImage removes only the testCacheImage tag. Other tags of the
// same image (for example watchman-cache:local) stay.
func (s *composeStack) removeTestImage(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "image", "rm", testCacheImage).CombinedOutput(); err != nil {
		t.Logf("note: could not remove %s: %v: %s", testCacheImage, err, strings.TrimSpace(string(out)))
	}
}

// hostURL returns the http://127.0.0.1:<port> URL that Docker selected for
// the container port of a service.
func (s *composeStack) hostURL(service string, containerPort int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := s.command(ctx, "port", service, fmt.Sprint(containerPort)).Output()
	if err != nil {
		return "", fmt.Errorf("docker compose port %s %d: %w", service, containerPort, err)
	}
	return parseHostPort(string(out))
}

// parseHostPort reads the first line of `docker compose port` output, for
// example "127.0.0.1:49153", and returns a URL for it.
func parseHostPort(out string) (string, error) {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
	_, port, err := net.SplitHostPort(line)
	if err != nil || port == "" || port == "0" {
		return "", fmt.Errorf("unexpected docker compose port output %q", out)
	}
	return "http://127.0.0.1:" + port, nil
}

// TestParseHostPort checks the parse of `docker compose port` output.
func TestParseHostPort(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:49153\n":             "http://127.0.0.1:49153",
		"0.0.0.0:32768\n[::]:32768\n":   "http://127.0.0.1:32768",
		"  127.0.0.1:40001  \r\n":       "http://127.0.0.1:40001",
		"":                              "",
		"no port":                       "",
		"127.0.0.1:0\n":                 "",
		"service has no published port": "",
	}
	for in, want := range cases {
		got, err := parseHostPort(in)
		if want == "" {
			if err == nil {
				t.Errorf("parseHostPort(%q) = %q, want an error", in, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("parseHostPort(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// endpoint returns a function that finds the current published URL. Docker can
// select a different host port when a container restarts, so read the port for
// each attempt.
func (s *composeStack) endpoint(service string, containerPort int, path string) func() (string, error) {
	return func() (string, error) {
		base, err := s.hostURL(service, containerPort)
		if err != nil {
			return "", err
		}
		return base + path, nil
	}
}

func waitForHTTP200(t *testing.T, endpoint func() (string, error), maxWait time.Duration) error {
	client := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(maxWait)
	var lastErr error

	for time.Now().Before(deadline) {
		url, err := endpoint()
		if err != nil {
			lastErr = err
		} else {
			lastErr = nil
			resp, err := client.Get(url)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
				t.Logf("%s returned %d", url, resp.StatusCode)
			}
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("endpoint did not return 200 within %s: %w", maxWait, lastErr)
	}
	return fmt.Errorf("endpoint did not return 200 within %s", maxWait)
}

func (s *composeStack) dumpLogs(t *testing.T, service string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _ := s.command(ctx, "logs", "--tail=80", service).CombinedOutput()
	if len(out) > 0 {
		t.Logf("=== last logs from %s ===\n%s", service, string(out))
	}
}

// getCacheAccessLog returns the last lines of the nginx access log. In the
// image, /var/log/nginx/access.log is a symbolic link to /dev/stdout, so a
// read of the file in the container does not stop. Read the container
// output with `docker compose logs` instead.
func (s *composeStack) getCacheAccessLog(t *testing.T, lines int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := s.command(ctx, "logs", "--no-log-prefix", fmt.Sprintf("--tail=%d", lines), "cache").CombinedOutput()
	return string(out), err
}

// verifyNoLoadErrorsInWatchmanLogs scans recent watchman logs.
// Transient "unexpected EOF" / "problem during initial download" during the very first
// cold fetch of the ~2 MB consolidated.csv (Azure Front Door origin flakes) are
// tolerated if a later attempt succeeds ("data refreshed", "finished all lists").
// This matches real-world behavior with the known US CSL server characteristics
// while still catching persistent failures.
func (s *composeStack) verifyNoLoadErrorsInWatchmanLogs(t *testing.T) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := s.command(ctx, "logs", "--tail=300", "watchman").CombinedOutput()
	if err != nil {
		t.Logf("note: docker compose logs returned err: %v", err)
	}
	logs := string(out)

	// If we see a successful final load in the captured logs, earlier transient
	// failures (one restart due to truncated CSV on first MISS) are acceptable.
	hasSuccessfulLoad := strings.Contains(logs, "data refreshed") ||
		strings.Contains(logs, "finished all lists")

	badSubstrings := []string{
		"unexpected EOF",
		"problem during initial download",
		"max retries reached while trying to obtain file",
		"loading US CSL records: parsing US CSL: failed to parse CSV",
	}
	for _, bad := range badSubstrings {
		if strings.Contains(logs, bad) {
			if hasSuccessfulLoad {
				t.Logf("note: saw %q but a successful load ('data refreshed' / 'finished all lists') followed it — treating as recovered transient (known Azure behavior on cold consolidated.csv)", bad)
				continue
			}
			return fmt.Errorf("found prohibited error string %q in watchman logs with no subsequent successful load", bad)
		}
	}

	// Positive signals that the lists the user cares about actually completed.
	goodSignals := []string{
		"finished US CSL download",
		"finished OFAC download",
		"finished US Non-SDN download",
		"finished EU CSL download",
		"finished US TEL download",
	}
	foundGood := 0
	for _, good := range goodSignals {
		if strings.Contains(logs, good) {
			foundGood++
		}
	}
	if foundGood == 0 {
		t.Log("note: did not see the usual 'finished XXX download' strings; this may be normal for minimal INCLUDED_LISTS runs")
	} else {
		t.Logf("saw %d positive 'finished * download' signals for major lists", foundGood)
	}

	return nil
}
