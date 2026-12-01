//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/siromivel/kindling/internal/backend"
	"github.com/siromivel/kindling/internal/litellm"
	"github.com/siromivel/kindling/internal/spec"
)

// TestIntegrationLiteLLM runs the stack from `kindling init -router litellm`
// with a middleware section: LiteLLM, Postgres and the edge.
func TestIntegrationLiteLLM(t *testing.T) {
	ctx := context.Background()
	stub := startStub(t)
	deadPort := freePort(t)
	image := buildEdgeImage(t)

	dir := t.TempDir()
	specPath, envPath := filepath.Join(dir, "kindling.yaml"), filepath.Join(dir, ".env")
	writeSpec := func(yaml string) {
		t.Helper()
		yaml = strings.NewReplacer("STUB_PORT", fmt.Sprint(stub.port), "DEAD_PORT", fmt.Sprint(deadPort)).Replace(yaml)
		if err := os.WriteFile(specPath, []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSpec(litellmSpec)
	if err := runInit([]string{"-dir", dir}); err != nil {
		t.Fatal(err)
	}
	port, edgePort := freePort(t), freePort(t)
	setEnv(t, envPath, "LITELLM_PORT", fmt.Sprint(port))
	setEnv(t, envPath, "KINDLING_PROXY_PORT", fmt.Sprint(edgePort))
	setEnv(t, envPath, "KINDLING_IMAGE", image)
	env, err := spec.ReadDotenv(envPath)
	if err != nil {
		t.Fatal(err)
	}
	masterKey := env["LITELLM_MASTER_KEY"]

	stack := &composeStack{t: t, dir: dir, project: "kindling-it-ll-" + randomSuffix()}
	t.Cleanup(stack.down)
	stack.up()

	baseURL := fmt.Sprintf("http://localhost:%d", port)
	apply := func(args ...string) error {
		return runPlan(ctx, append([]string{"-f", specPath}, args...), true)
	}
	// api calls LiteLLM as an admin would, outside kindling.
	api := func(method, path string, body, out any) {
		t.Helper()
		data, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, baseURL+path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+masterKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: HTTP %d %s", method, path, resp.StatusCode, got)
		}
		if out != nil {
			if err := json.Unmarshal(got, out); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("apply from scratch", func(t *testing.T) {
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		assertNoChanges(t, specPath)
	})

	// Clients get keys limited to the endpoints they may call, so everything
	// below (fallback in particular) has to work with one.
	var key struct{ Key string }
	api("POST", "/key/generate", map[string]any{"models": []string{"single", "split", "resilient", "quiet"}}, &key)
	chat := func(t *testing.T, endpoint string) string {
		t.Helper()
		return chatAt(t, baseURL+"/v1", key.Key, endpoint)
	}

	t.Run("needs a key", func(t *testing.T) {
		for _, path := range []string{"/v1/models", "/credentials", "/v2/model/info"} {
			resp, err := http.Get(baseURL + path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("GET %s without a key: HTTP %d, want 401", path, resp.StatusCode)
			}
		}
	})

	t.Run("traffic split", func(t *testing.T) {
		counts := map[string]int{}
		for range 40 {
			counts[chat(t, "split")]++
		}
		if counts["model-a"] <= counts["model-b"] || counts["model-b"] == 0 {
			t.Errorf("responses by model = %v, want mostly model-a and some model-b", counts)
		}
	})

	t.Run("fallback in order", func(t *testing.T) {
		stub.reset()
		start := time.Now()
		if got := chat(t, "resilient"); got != "Org/model-c" {
			t.Errorf("resilient endpoint answered from %q, want the first working fallback", got)
		}
		// With LiteLLM's default retries this takes seconds.
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("falling back took %s", d)
		}
		if n := len(stub.auths()); n != 1 {
			t.Errorf("%d requests reached the stub, want 1", n)
		}
	})

	t.Run("usage tracking", func(t *testing.T) {
		for range 3 {
			chat(t, "quiet")
		}
		// Logs are written in batches, up to a minute apart. By the time
		// these show up, quiet's would have, too.
		chat(t, "single")
		eventually(t, 2*time.Minute, func() string {
			if n := stack.spendLogs("single"); n != 1 {
				return fmt.Sprintf("%d spend logs for single, want 1", n)
			}
			return ""
		})
		if n := stack.spendLogs("split"); n != 40 {
			t.Errorf("%d spend logs for split, want 40", n)
		}
		// Its route fails, so this is about the fallback's deployment, too.
		if n := stack.spendLogs("quiet"); n != 0 {
			t.Errorf("%d spend logs for quiet, want none", n)
		}
	})

	t.Run("credentials reach the upstream", func(t *testing.T) {
		stub.reset()
		chat(t, "single")
		if got := stub.auths(); !slices.Equal(got, []string{"Bearer sk-stub-key-0001"}) {
			t.Errorf("stub saw Authorization %v", got)
		}
	})

	t.Run("edge", func(t *testing.T) {
		edgeURL := fmt.Sprintf("http://localhost:%d/v1", edgePort)
		for range 2 {
			if got := chatAt(t, edgeURL, key.Key, "single"); got != "model-a" {
				t.Errorf("edge answered from %q", got)
			}
		}
		// The client's key is passed on, so a bad one is refused even for
		// a cached prompt.
		req, _ := http.NewRequest("POST", edgeURL+"/chat/completions",
			strings.NewReader(`{"model":"single","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer sk-wrong")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("edge with a bad key: HTTP %d, want 401", resp.StatusCode)
		}
	})

	t.Run("updates", func(t *testing.T) {
		writeSpec(strings.NewReplacer(
			"sk-stub-key-0001", "sk-stub-key-ab01", // same mask
			"weight: 80", "weight: 30",
			"weight: 20", "weight: 70",
			"model: model-a}", "model: model-a2}",
		).Replace(litellmSpec))
		assertChanges(t, specPath, backend.Options{}, []string{
			"~ connection stub (credentials changed)",
			"~ endpoint quiet (a model: openai/model-a → openai/model-a2)",
			"~ endpoint single (a model: openai/model-a → openai/model-a2)",
			"~ endpoint split ([a 80%, b 20%] → [a 30%, b 70%]; a model: openai/model-a → openai/model-a2)",
		})
		if err := runPlan(ctx, []string{"-f", specPath, "-detailed-exitcode"}, false); !errors.Is(err, errChanges) {
			t.Fatalf("plan -detailed-exitcode = %v, want errChanges", err)
		}
		if err := apply(); err != nil {
			t.Fatal(err)
		}
		assertNoChanges(t, specPath)
		eventually(t, 30*time.Second, func() string {
			stub.reset()
			if got := chat(t, "single"); got != "model-a2" {
				return fmt.Sprintf("single endpoint answered from %q, want model-a2", got)
			}
			if got := stub.auths(); !slices.Equal(got, []string{"Bearer sk-stub-key-ab01"}) {
				return fmt.Sprintf("stub saw Authorization %v, want the new key", got)
			}
			return ""
		})
	})

	t.Run("survives a restart", func(t *testing.T) {
		if out, err := stack.compose("restart", "litellm"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		stack.up()
		assertNoChanges(t, specPath)
		if got := chat(t, "resilient"); got != "Org/model-c" {
			t.Errorf("resilient endpoint answered from %q after a restart", got)
		}
	})

	t.Run("prune leaves hand-made objects alone", func(t *testing.T) {
		api("POST", "/credentials", map[string]any{
			"credential_name": "handmade", "credential_values": map[string]string{"api_key": "sk-hand-123"}, "credential_info": map[string]string{},
		}, nil)
		api("POST", "/model/new", map[string]any{
			"model_name": "handmade", "litellm_params": map[string]string{"model": "openai/x", "litellm_credential_name": "handmade"},
		}, nil)

		writeSpec(litellmSmallSpec)
		assertChanges(t, specPath, backend.Options{Prune: true}, []string{
			"- endpoint quiet", "- endpoint resilient", "- endpoint split", "- connection dead",
		})
		if err := apply("-prune"); err != nil {
			t.Fatal(err)
		}
		assertNoChanges(t, specPath)

		client := &litellm.Client{BaseURL: baseURL, HTTP: http.DefaultClient, MasterKey: masterKey}
		creds, err := client.ListCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		deployments, err := client.ListDeployments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, c := range creds {
			names = append(names, "connection "+c.Name)
		}
		for _, d := range deployments {
			names = append(names, "endpoint "+d.Name)
		}
		slices.Sort(names)
		if want := []string{"connection handmade", "connection stub", "endpoint handmade", "endpoint single"}; !slices.Equal(names, want) {
			t.Errorf("left after prune: %v, want %v", names, want)
		}
	})

	t.Run("refuses to take over hand-made objects", func(t *testing.T) {
		writeSpec(strings.Replace(litellmSmallSpec, "  single:", "  handmade: {route: [a]}\n  single:", 1))
		s, b := load(t, specPath)
		_, err := b.Plan(ctx, s, backend.Options{})
		if err == nil || !strings.Contains(err.Error(), `endpoint "handmade" already exists in LiteLLM but wasn't created by kindling`) {
			t.Errorf("plan err = %v", err)
		}
	})
}

// spendLogs counts an endpoint's successful requests in LiteLLM's spend logs.
func (c *composeStack) spendLogs(endpoint string) int {
	c.t.Helper()
	out, err := c.compose("exec", "-T", "postgres", "psql", "-U", "litellm", "-d", "litellm", "-tAc",
		`select count(*) from "LiteLLM_SpendLogs" where status = 'success' and model_group = '`+endpoint+`'`)
	var n int
	if _, scanErr := fmt.Sscan(string(out), &n); err != nil || scanErr != nil {
		c.t.Fatalf("reading spend logs: %v\n%s", err, out)
	}
	return n
}

const litellmSpec = `
router:
  type: litellm
  url: http://localhost:${LITELLM_PORT:-4000}
connections:
  stub: {type: openai-compatible, base_url: "http://host.docker.internal:STUB_PORT/v1", api_key: sk-stub-key-0001}
  dead: {type: openai-compatible, base_url: "http://host.docker.internal:DEAD_PORT/v1"}
models:
  a: {connection: stub, model: model-a}
  b: {connection: stub, model: model-b}
  c: {connection: stub, model: Org/model-c}
  broken: {connection: dead, model: nothing}
  broken2: {connection: dead, model: nothing2}
endpoints:
  single: {route: [a]}
  split:
    route:
      - {model: a, weight: 80}
      - {model: b, weight: 20}
  resilient:
    route: [broken]
    fallback: [broken2, c, b]
  quiet:
    route: [broken]
    fallback: [a]
    usage_tracking: false
middleware:
  stages:
    - {type: cache, on_error: fail_open, ttl: 1h, max_entries: 100}
`

const litellmSmallSpec = `
router:
  type: litellm
  url: http://localhost:${LITELLM_PORT:-4000}
connections:
  stub: {type: openai-compatible, base_url: "http://host.docker.internal:STUB_PORT/v1", api_key: sk-stub-key-ab01}
models:
  a: {connection: stub, model: model-a2}
endpoints:
  single: {route: [a]}
`
