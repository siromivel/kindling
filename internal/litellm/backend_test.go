package litellm

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/siromivel/kindling/internal/backend"
	"github.com/siromivel/kindling/internal/spec"
)

const testSpec = `
router: {type: litellm}
connections:
  openai: {type: openai, api_key: sk-proj-abcdefgh1234}
  vllm: {type: openai-compatible, base_url: "http://host.docker.internal:8000/v1"}
  ollama: {type: ollama}
models:
  gpt: {connection: openai, model: gpt-5}
  qwen: {connection: vllm, model: Qwen/Qwen3-32B}
  llama: {connection: ollama, model: "llama3.3:70b"}
endpoints:
  chat:
    route:
      - {model: gpt, weight: 80}
      - {model: qwen, weight: 20}
    fallback: [llama]
  local:
    route: [qwen]
    usage_tracking: false
`

func mustParse(t *testing.T, y string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse([]byte(y), spec.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if ps := s.Validate(); spec.HasErrors(ps) {
		t.Fatal(ps)
	}
	return s
}

func apply(t *testing.T, b *Backend, y string, opts backend.Options) []string {
	t.Helper()
	p, err := b.Plan(context.Background(), mustParse(t, y), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range p.Changes {
		out = append(out, c.String())
	}
	return out
}

func assertChanges(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("changes:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func wantPlanError(t *testing.T, b *Backend, y string, opts backend.Options, want string) {
	t.Helper()
	_, err := b.Plan(context.Background(), mustParse(t, y), opts)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("plan err = %v, want %q", err, want)
	}
}

func TestApplyFromScratchThenNoop(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	fake.pageSize = 2 // the 4 deployments span pages

	assertChanges(t, apply(t, b, testSpec, backend.Options{}),
		"+ connection ollama", "+ connection openai", "+ connection vllm",
		"+ endpoint chat ([gpt 80%, qwen 20%] fallback [llama])", "+ endpoint local ([qwen 100%])")

	for _, tc := range []struct {
		endpoint, model, upstream, credential string
		weight, order                         float64
		noLog                                 bool
	}{
		{"chat", "gpt", "openai/gpt-5", "openai", 80, 1, false},
		{"chat", "qwen", "openai/Qwen/Qwen3-32B", "vllm", 20, 1, false},
		{"chat", "llama", "openai/llama3.3:70b", "ollama", 100, 2, false},
		{"local", "qwen", "openai/Qwen/Qwen3-32B", "vllm", 100, 1, true},
	} {
		p := fake.find(t, tc.endpoint, tc.model)
		if p["model"] != tc.upstream || p["litellm_credential_name"] != tc.credential ||
			p["weight"] != tc.weight || p["order"] != tc.order || p["no-log"] != tc.noLog {
			t.Errorf("%s/%s = %v, want %+v", tc.endpoint, tc.model, p, tc)
		}
	}

	for name, want := range map[string][2]any{
		"openai": {"sk-proj-abcdefgh1234", nil},
		"vllm":   {noAPIKey, "http://host.docker.internal:8000/v1"},
		"ollama": {noAPIKey, "http://host.docker.internal:11434/v1"},
	} {
		v := fake.credentials[name].Values
		if got := [2]any{v["api_key"], v["api_base"]}; got != want {
			t.Errorf("credential %s = %v, want %v", name, got, want)
		}
	}

	assertChanges(t, apply(t, b, testSpec, backend.Options{}))
}

func TestApplyUpdates(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})

	updated := strings.NewReplacer(
		"sk-proj-abcdefgh1234", "sk-proj-newkey995678",
		"8000/v1", "8001/v1",
		"model: gpt-5}", "model: gpt-5.1}",
		"weight: 80", "weight: 60", "weight: 20", "weight: 40",
		"usage_tracking: false", "usage_tracking: true",
	).Replace(testSpec)
	assertChanges(t, apply(t, b, updated, backend.Options{}),
		"~ connection openai (credentials changed)",
		"~ connection vllm (base_url: http://host.docker.internal:8000/v1 → http://host.docker.internal:8001/v1)",
		"~ endpoint chat ([gpt 80%, qwen 20%] fallback [llama] → [gpt 60%, qwen 40%] fallback [llama]; gpt model: openai/gpt-5 → openai/gpt-5.1)",
		"~ endpoint local (usage_tracking: false → true)")
	if v := fake.credentials["openai"].Values["api_key"]; v != "sk-proj-newkey995678" {
		t.Errorf("openai key = %q", v)
	}
	assertChanges(t, apply(t, b, updated, backend.Options{}))
}

// The fallback becomes the route: LiteLLM must never be left without a
// deployment for the endpoint along the way.
func TestRouteChangesRemoveLast(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	fake.calls = nil

	changed := strings.Replace(testSpec, `    route:
      - {model: gpt, weight: 80}
      - {model: qwen, weight: 20}
    fallback: [llama]
`, "    route: [llama]\n    fallback: [other]\n", 1)
	changed = strings.Replace(changed, "endpoints:", "  other: {connection: vllm, model: other}\nendpoints:", 1)
	assertChanges(t, apply(t, b, changed, backend.Options{}),
		"~ endpoint chat ([gpt 80%, qwen 20%] fallback [llama] → [llama 100%] fallback [other])")
	want := []string{"PATCH", "POST /model/new", "POST /model/delete", "POST /model/delete"}
	for i, c := range fake.calls {
		if i >= len(want) || !strings.HasPrefix(c, want[i]) {
			t.Fatalf("calls = %v, want %v", fake.calls, want)
		}
	}
	assertChanges(t, apply(t, b, changed, backend.Options{}))
}

func TestConnectionSwap(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	swapped := strings.Replace(testSpec, "qwen: {connection: vllm", "qwen: {connection: ollama", 1)
	assertChanges(t, apply(t, b, swapped, backend.Options{}),
		"~ endpoint chat (qwen connection: vllm → ollama)",
		"~ endpoint local (qwen connection: vllm → ollama)")
}

// An apply that failed halfway leaves some deployments; the next one finishes.
func TestResumesPartialEndpoint(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	fake.deployments = fake.deployments[:1] // only chat's gpt
	assertChanges(t, apply(t, b, testSpec, backend.Options{}),
		"~ endpoint chat ([gpt 80%] → [gpt 80%, qwen 20%] fallback [llama])",
		"+ endpoint local ([qwen 100%])")
	assertChanges(t, apply(t, b, testSpec, backend.Options{}))
}

func TestKeyDriftBehindTheSameMask(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	sameMask := strings.Replace(testSpec, "sk-proj-abcdefgh1234", "sk-proj-ZZZZZZZZ1234", 1)
	assertChanges(t, apply(t, b, sameMask, backend.Options{}), "~ connection openai (credentials changed)")
}

func TestKeyChangedInTheUI(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	fake.credentials["openai"].Values["api_key"] = "sk-by-hand-9999"
	assertChanges(t, apply(t, b, testSpec, backend.Options{}), "~ connection openai (credentials changed)")
}

func TestRotateSecrets(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	assertChanges(t, apply(t, b, testSpec, backend.Options{RotateSecrets: true}),
		"~ connection ollama (credentials re-sent)",
		"~ connection openai (credentials re-sent)",
		"~ connection vllm (credentials re-sent)")
}

func TestClearBaseURL(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	withBase := strings.Replace(testSpec, "api_key: sk-proj-abcdefgh1234",
		`api_key: sk-proj-abcdefgh1234, base_url: "https://proxy.example.com/v1"`, 1)
	apply(t, b, withBase, backend.Options{})
	assertChanges(t, apply(t, b, testSpec, backend.Options{}),
		"~ connection openai (base_url: https://proxy.example.com/v1 → (none))")
	assertChanges(t, apply(t, b, testSpec, backend.Options{}))
}

func TestProviderChange(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	wantPlanError(t, b, strings.Replace(testSpec, "{type: openai,", "{type: anthropic,", 1), backend.Options{},
		`connection "openai" changed provider (openai → anthropic)`)
}

const smallSpec = `
router: {type: litellm}
connections:
  openai: {type: openai, api_key: sk-proj-abcdefgh1234}
models:
  gpt: {connection: openai, model: gpt-5}
endpoints:
  chat: {route: [gpt]}
`

// addByHand sets up a model the way the LiteLLM UI would, with params that
// kindling doesn't know how to read.
func (f *fakeProxy) addByHand(name, credential string) {
	f.deployments = append(f.deployments, &fakeDeployment{
		Name:   name,
		Params: map[string]any{"model": "openai/x", "weight": "not a number", "litellm_credential_name": credential},
		Info:   map[string]any{"id": "hand-" + name},
	})
}

func TestPrune(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	fake.credentials["manual"] = &Credential{Name: "manual", Values: map[string]any{}, Info: map[string]any{}}
	fake.addByHand("manual", "manual")
	fake.addByHand("local", "manual") // added to a kindling endpoint

	p, err := b.Plan(context.Background(), mustParse(t, smallSpec), backend.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"endpoint local", "connection ollama", "connection vllm"}; !slices.Equal(p.Unmanaged, want) {
		t.Errorf("unmanaged = %v, want %v", p.Unmanaged, want)
	}

	assertChanges(t, apply(t, b, smallSpec, backend.Options{Prune: true}),
		"~ endpoint chat ([gpt 80%, qwen 20%] fallback [llama] → [gpt 100%])",
		"- endpoint local", "- connection ollama", "- connection vllm")
	if len(fake.credentials) != 2 || fake.credentials["manual"] == nil {
		t.Errorf("credentials after prune: %v", fake.credentials)
	}
	var left []string
	for _, d := range fake.deployments {
		left = append(left, d.Info["id"].(string))
	}
	if len(left) != 3 || !slices.Contains(left, "hand-manual") || !slices.Contains(left, "hand-local") {
		t.Errorf("deployments after prune: %v", left)
	}
}

func TestPruneKeepsConnectionsOthersUse(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	apply(t, b, testSpec, backend.Options{})
	fake.addByHand("manual", "vllm")
	wantPlanError(t, b, smallSpec, backend.Options{Prune: true},
		`can't prune connection "vllm": model group "manual" in LiteLLM, which wasn't created by kindling, uses it`)
}

func TestRefusesObjectsNotCreatedByKindling(t *testing.T) {
	t.Parallel()
	fake, b := newFakeProxy(t)
	fake.credentials["openai"] = &Credential{Name: "openai", Values: map[string]any{"api_key": "sk-x"}}
	fake.addByHand("chat", "openai")
	for _, want := range []string{
		`connection "openai" already exists in LiteLLM but wasn't created by kindling`,
		`endpoint "chat" already exists in LiteLLM but wasn't created by kindling`,
	} {
		wantPlanError(t, b, testSpec, backend.Options{}, want)
	}
}

func TestMasterKey(t *testing.T) {
	t.Parallel()
	_, b := newFakeProxy(t)
	b.Client.MasterKey = ""
	wantPlanError(t, b, testSpec, backend.Options{}, "LITELLM_MASTER_KEY isn't set")
	b.Client.MasterKey = "sk-wrong"
	wantPlanError(t, b, testSpec, backend.Options{}, "Authentication Error (HTTP 401)")
}

func TestAPIBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		conn spec.Connection
		want string
	}{
		{spec.Connection{Type: "openai"}, ""},
		{spec.Connection{Type: "openai", BaseURL: "https://proxy.example.com/v1/"}, "https://proxy.example.com/v1"},
		{spec.Connection{Type: "ollama"}, "http://host.docker.internal:11434/v1"},
		{spec.Connection{Type: "anthropic", BaseURL: "https://proxy.example.com/v1"}, "https://proxy.example.com"},
		{spec.Connection{Type: "anthropic", BaseURL: "https://proxy.example.com"}, "https://proxy.example.com"},
	} {
		if got := apiBase(tc.conn); got != tc.want {
			t.Errorf("apiBase(%+v) = %q, want %q", tc.conn, got, tc.want)
		}
	}
}

func TestFingerprint(t *testing.T) {
	t.Parallel()
	fp, err := fingerprint("sk-master", "key")
	if err != nil {
		t.Fatal(err)
	}
	if !fingerprintMatches(fp, "sk-master", "key") {
		t.Error("a fingerprint should match its own key")
	}
	if fingerprintMatches(fp, "sk-master", "other") {
		t.Error("matched another key")
	}
	if fingerprintMatches(fp, "sk-other", "key") {
		t.Error("matched without the master key, so a database dump is enough to test guesses")
	}
	if again, _ := fingerprint("sk-master", "key"); again == fp {
		t.Error("fingerprints aren't salted")
	}
	for _, bad := range []string{"", ":", "zz:00", fp[:33]} {
		if fingerprintMatches(bad, "sk-master", "key") {
			t.Errorf("matched malformed fingerprint %q", bad)
		}
	}
}

func TestMaskValue(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"abc": "*****", "abcd": "*****", "sk-stub-key-0001": "sk****01"} {
		if got := maskValue(in); got != want {
			t.Errorf("maskValue(%q) = %q, want %q", in, got, want)
		}
	}
}

// The edge builds its backend with a nil env, so it never holds the master
// key, even one set in its process environment.
func TestNewWithoutSettings(t *testing.T) {
	t.Setenv("LITELLM_MASTER_KEY", "sk-from-process")
	s := &spec.Spec{Router: spec.Router{URL: "http://litellm:4000"}}
	if key := New(s, nil).Client.MasterKey; key != "" {
		t.Errorf("New(nil env) has master key %q", key)
	}
	if key := New(s, spec.Env{}).Client.MasterKey; key != "sk-from-process" {
		t.Errorf("New(env) has master key %q, want the process environment's", key)
	}
}
