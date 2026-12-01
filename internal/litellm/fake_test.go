package litellm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testKey = "sk-master"

// fakeProxy is an in-memory stand-in for LiteLLM's management API that follows
// its update semantics: updates merge, and null means "unchanged".
type fakeProxy struct {
	mu          sync.Mutex
	nextID      int
	credentials map[string]*Credential // with plaintext values
	deployments []*fakeDeployment
	pageSize    int // caps the page size, to exercise paging
	calls       []string
}

type fakeDeployment struct {
	Name   string         `json:"model_name"`
	Params map[string]any `json:"litellm_params"`
	Info   map[string]any `json:"model_info"`
}

func newFakeProxy(t *testing.T) (*fakeProxy, *Backend) {
	f := &fakeProxy{credentials: map[string]*Credential{}, pageSize: 500}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &Backend{Client: &Client{BaseURL: srv.URL, HTTP: srv.Client(), MasterKey: testKey}}
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		if v != nil {
			dst[k] = v
		}
	}
}

func (f *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		reply(map[string]any{"error": map[string]any{"message": msg, "code": strconv.Itoa(code)}})
	}
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		fail(401, "Authentication Error")
		return
	}
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	}

	switch path := r.URL.Path; {
	case r.Method == "GET" && path == "/credentials":
		out := []Credential{}
		for _, c := range f.credentials {
			masked := Credential{Name: c.Name, Info: c.Info, Values: map[string]any{}}
			merge(masked.Values, c.Values)
			if key, ok := c.Values["api_key"].(string); ok {
				masked.Values["api_key"] = maskValue(key)
			}
			out = append(out, masked)
		}
		reply(map[string]any{"success": true, "credentials": out})
	case r.Method == "POST" && path == "/credentials":
		var c Credential
		json.NewDecoder(r.Body).Decode(&c)
		if f.credentials[c.Name] != nil {
			fail(409, "Credential '"+c.Name+"' already exists")
			return
		}
		f.credentials[c.Name] = &c
		reply(map[string]any{"success": true})
	case strings.HasPrefix(path, "/credentials/"):
		name := strings.TrimPrefix(path, "/credentials/")
		have := f.credentials[name]
		if have == nil {
			fail(404, "Credential not found")
			return
		}
		if r.Method == "DELETE" {
			delete(f.credentials, name) // even when deployments use it
		} else {
			var c Credential
			json.NewDecoder(r.Body).Decode(&c)
			merge(have.Values, c.Values)
			merge(have.Info, c.Info)
		}
		reply(map[string]any{"success": true})

	case path == "/v2/model/info":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		size = min(size, f.pageSize)
		start := min((page-1)*size, len(f.deployments))
		end := min(start+size, len(f.deployments))
		reply(map[string]any{
			"data":        f.deployments[start:end],
			"total_pages": (len(f.deployments) + size - 1) / size, // 0 when empty
		})
	case path == "/model/new":
		d := &fakeDeployment{}
		json.NewDecoder(r.Body).Decode(d)
		if d.Info == nil {
			d.Info = map[string]any{}
		}
		f.nextID++
		d.Info["id"] = fmt.Sprintf("id-%d", f.nextID)
		f.deployments = append(f.deployments, d)
		reply(map[string]any{"model_id": d.Info["id"]})
	case r.Method == "PATCH" && strings.HasPrefix(path, "/model/"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/model/"), "/update")
		for i, d := range f.deployments {
			if d.Info["id"] == id {
				var body fakeDeployment
				json.NewDecoder(r.Body).Decode(&body)
				merge(d.Params, body.Params)
				// LiteLLM lists an updated deployment last.
				f.deployments = append(append(f.deployments[:i:i], f.deployments[i+1:]...), d)
				reply(d)
				return
			}
		}
		fail(404, "model not found")
	case path == "/model/delete":
		var body struct{ ID string }
		json.NewDecoder(r.Body).Decode(&body)
		for i, d := range f.deployments {
			if d.Info["id"] == body.ID {
				f.deployments = append(f.deployments[:i:i], f.deployments[i+1:]...)
				reply(struct{}{})
				return
			}
		}
		fail(400, "Model with id="+body.ID+" not found in db")
	default:
		fail(404, "Not Found")
	}
}

// find returns the params of an endpoint's deployment of a kindling model.
func (f *fakeProxy) find(t *testing.T, endpoint, model string) map[string]any {
	t.Helper()
	for _, d := range f.deployments {
		if d.Name == endpoint && d.Info["kindling_model"] == model {
			return d.Params
		}
	}
	t.Fatalf("no deployment of %s in %s", model, endpoint)
	return nil
}
