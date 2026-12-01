package litellm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/siromivel/kindling/internal/backend"
	"github.com/siromivel/kindling/internal/middleware"
	"github.com/siromivel/kindling/internal/spec"
)

// owner marks objects kindling created (managed_by in credential_info and
// model_info), so it never touches or prunes anything set up another way.
const owner = "kindling"

// Backend maps connections to LiteLLM credentials, and endpoints to groups of
// deployments, one for each model the endpoint routes to or falls back to.
// LiteLLM has nothing for a model on its own, so models only show up in the
// deployments of the endpoints that use them.
type Backend struct {
	Client *Client
}

// New returns a backend for the spec's router. The master key comes from env;
// only Plan needs it.
func New(s *spec.Spec, env spec.Env) *Backend {
	key, _ := env.Lookup("LITELLM_MASTER_KEY")
	return &Backend{Client: &Client{
		BaseURL:   s.Router.URL,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		MasterKey: key,
	}}
}

// RequiredEnv is empty: LiteLLM lets admins point credentials at any address.
func (b *Backend) RequiredEnv(s *spec.Spec) []backend.EnvRequirement { return nil }

func (b *Backend) InferenceURL(s *spec.Spec) string { return s.Router.URL + "/v1" }

// TraceExporter is nil: LiteLLM has nowhere to store the edge's spans.
func (b *Backend) TraceExporter(s *spec.Spec) middleware.Exporter { return nil }

func (b *Backend) ApplyNote(s *spec.Spec) string {
	return fmt.Sprintf("OpenAI-compatible clients can use %s with model set to an endpoint name, and a LiteLLM key.\n"+
		"Create keys for clients in the admin UI at %s/ui.", b.InferenceURL(s), s.Router.URL)
}

func (b *Backend) Plan(ctx context.Context, s *spec.Spec, opts backend.Options) (*backend.Plan, error) {
	credentials, err := b.Client.ListCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing connections: %w", err)
	}
	deployments, err := b.Client.ListDeployments(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing endpoints: %w", err)
	}

	p := &planner{
		c:           b.Client,
		s:           s,
		opts:        opts,
		credentials: map[string]Credential{},
		endpoints:   map[string][]Deployment{},
	}
	for _, x := range credentials {
		p.credentials[x.Name] = x
	}
	for _, x := range deployments {
		p.endpoints[x.Name] = append(p.endpoints[x.Name], x)
	}

	p.planCredentials()
	p.planEndpoints()
	p.planPrune()
	if err := errors.Join(p.errs...); err != nil {
		return nil, err
	}
	return &p.plan, nil
}

type planner struct {
	c    *Client
	s    *spec.Spec
	opts backend.Options

	credentials map[string]Credential
	endpoints   map[string][]Deployment // by group name

	plan backend.Plan
	errs []error
}

func (p *planner) add(c backend.Change) { p.plan.Changes = append(p.plan.Changes, c) }

func (p *planner) notOwned(kind, name string) {
	p.errs = append(p.errs, fmt.Errorf(
		"%s %q already exists in LiteLLM but wasn't created by kindling; rename it in kindling.yaml or delete it in the LiteLLM UI",
		kind, name))
}

func (c Credential) owned() bool { return c.Info[infoManagedBy] == owner }

func (d Deployment) owned() bool { return d.Info.ManagedBy == owner }

func str(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func (p *planner) planCredentials() {
	for _, name := range p.s.ConnectionNames() {
		conn := p.s.Connections[name]
		key, base, prov := apiKey(conn), apiBase(conn), provider(conn)

		have, exists := p.credentials[name]
		if !exists {
			p.add(backend.Change{Action: backend.Create, Kind: "connection", Name: name, Run: func(ctx context.Context) error {
				fp, err := fingerprint(p.c.MasterKey, key)
				if err != nil {
					return err
				}
				values := map[string]any{"api_key": key}
				if base != "" {
					values["api_base"] = base
				}
				return p.c.CreateCredential(ctx, Credential{Name: name, Values: values, Info: map[string]any{
					infoManagedBy: owner, infoProvider: prov, infoFingerprint: fp,
				}})
			}})
			continue
		}
		if !have.owned() {
			p.notOwned("connection", name)
			continue
		}
		if was := str(have.Info, infoProvider); was != prov {
			// Deployments are updated after credentials, so in between the
			// new provider's key would go to the old provider.
			p.errs = append(p.errs, fmt.Errorf(
				"connection %q changed provider (%s → %s), which can't be updated in place; give the connection a new name",
				name, was, prov))
			continue
		}

		// LiteLLM merges updates into what's stored.
		update := Credential{Name: name, Values: map[string]any{}, Info: map[string]any{}}
		var details []string
		changed := str(have.Values, "api_key") != maskValue(key) || !fingerprintMatches(str(have.Info, infoFingerprint), p.c.MasterKey, key)
		if changed || p.opts.RotateSecrets {
			fp, err := fingerprint(p.c.MasterKey, key)
			if err != nil {
				p.errs = append(p.errs, fmt.Errorf("connection %q: %w", name, err))
				continue
			}
			update.Values["api_key"] = key
			update.Info[infoFingerprint] = fp
			if p.opts.RotateSecrets {
				details = append(details, "credentials re-sent")
			} else {
				details = append(details, "credentials changed")
			}
		}
		if was := str(have.Values, "api_base"); was != base {
			// A blank api_base means the provider's default; null would mean
			// "unchanged".
			update.Values["api_base"] = base
			details = append(details, fmt.Sprintf("base_url: %s → %s", orNone(was), orNone(base)))
		}
		if len(details) > 0 {
			p.add(backend.Change{Action: backend.Update, Kind: "connection", Name: name, Details: details, Run: func(ctx context.Context) error {
				return p.c.UpdateCredential(ctx, update)
			}})
		}
	}
}

// desired returns the deployments an endpoint needs, in spec order.
func (p *planner) desired(name string) []Deployment {
	e := p.s.Endpoints[name]
	var out []Deployment
	add := func(model string, weight, order int) {
		m := p.s.Models[model]
		out = append(out, Deployment{
			Name: name,
			Params: Params{
				Model:      provider(p.s.Connections[m.Connection]) + "/" + m.Model,
				Credential: m.Connection,
				Weight:     float64(weight),
				Order:      float64(order),
				NoLog:      !e.TrackUsage(),
			},
			Info: Info{ManagedBy: owner, Model: model},
		})
	}
	for i, w := range e.Weights() {
		add(e.Route[i].Model, w, 1)
	}
	for i, model := range e.Fallback {
		add(model, 100, i+2)
	}
	return out
}

func describe(ds []Deployment) string {
	var route, fallback []string
	for _, d := range ds {
		if d.Params.Order > 1 {
			fallback = append(fallback, d.Info.Model)
		} else {
			route = append(route, fmt.Sprintf("%s %.0f%%", d.Info.Model, d.Params.Weight))
		}
	}
	s := "[" + strings.Join(route, ", ") + "]"
	if len(fallback) > 0 {
		s += " fallback [" + strings.Join(fallback, ", ") + "]"
	}
	return s
}

// orderLike sorts deployments (LiteLLM returns them in no particular order)
// to follow the spec's order, so plan output reads as a diff.
func orderLike(ds, want []Deployment) {
	rank := func(d Deployment) int {
		i := slices.IndexFunc(want, func(w Deployment) bool { return w.Info.Model == d.Info.Model })
		if i < 0 {
			return len(want)
		}
		return i
	}
	slices.SortStableFunc(ds, func(a, b Deployment) int {
		if a.Params.Order != b.Params.Order {
			return int(a.Params.Order - b.Params.Order)
		}
		if ra, rb := rank(a), rank(b); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Info.Model+a.Info.ID, b.Info.Model+b.Info.ID)
	})
}

func (p *planner) planEndpoints() {
	for _, name := range p.s.EndpointNames() {
		want := p.desired(name)
		have := slices.Clone(p.endpoints[name])
		if slices.ContainsFunc(have, func(d Deployment) bool { return !d.owned() }) {
			p.notOwned("endpoint", name)
			continue
		}
		orderLike(have, want)

		byModel := map[string]Deployment{}
		var remove []Deployment
		for _, d := range have {
			_, dup := byModel[d.Info.Model]
			wanted := slices.ContainsFunc(want, func(w Deployment) bool { return w.Info.Model == d.Info.Model })
			if dup || !wanted {
				remove = append(remove, d)
				continue
			}
			byModel[d.Info.Model] = d
		}

		// Removals come last, so the endpoint always has something to serve.
		var steps []func(context.Context) error
		var details []string
		if was, now := describe(have), describe(want); was != now {
			details = append(details, was+" → "+now)
		}
		for _, w := range want {
			h, exists := byModel[w.Info.Model]
			if !exists {
				steps = append(steps, func(ctx context.Context) error { return p.c.CreateDeployment(ctx, w) })
				continue
			}
			if h.Params == w.Params {
				continue
			}
			steps = append(steps, func(ctx context.Context) error { return p.c.UpdateDeployment(ctx, h.Info.ID, w.Params) })
			if h.Params.Credential != w.Params.Credential {
				details = append(details, fmt.Sprintf("%s connection: %s → %s", w.Info.Model, orNone(h.Params.Credential), w.Params.Credential))
			}
			if h.Params.Model != w.Params.Model {
				details = append(details, fmt.Sprintf("%s model: %s → %s", w.Info.Model, h.Params.Model, w.Params.Model))
			}
		}
		for _, d := range remove {
			steps = append(steps, func(ctx context.Context) error { return p.c.DeleteDeployment(ctx, d.Info.ID) })
		}
		if len(steps) == 0 {
			continue
		}
		if len(have) > 0 && have[0].Params.NoLog != want[0].Params.NoLog {
			details = append(details, fmt.Sprintf("usage_tracking: %t → %t", !have[0].Params.NoLog, !want[0].Params.NoLog))
		}
		if len(details) == 0 {
			details = append(details, "routing settings")
		}

		c := backend.Change{Action: backend.Update, Kind: "endpoint", Name: name, Details: details}
		if len(have) == 0 {
			c.Action, c.Details = backend.Create, []string{describe(want)}
		}
		c.Run = func(ctx context.Context) error {
			for _, step := range steps {
				if err := step(ctx); err != nil {
					return err
				}
			}
			return nil
		}
		p.add(c)
	}
}

// planPrune handles kindling-created objects that were removed from the spec.
// Endpoints go before the connections they use.
func (p *planner) planPrune() {
	prune := func(kind, name string, del func(context.Context) error) {
		if !p.opts.Prune {
			p.plan.Unmanaged = append(p.plan.Unmanaged, kind+" "+name)
			return
		}
		p.add(backend.Change{Action: backend.Delete, Kind: kind, Name: name, Run: del})
	}
	for _, name := range slices.Sorted(maps.Keys(p.endpoints)) {
		if _, ok := p.s.Endpoints[name]; ok {
			continue
		}
		// Others may have added deployments of their own to the group.
		var ids []string
		for _, d := range p.endpoints[name] {
			if d.owned() {
				ids = append(ids, d.Info.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		prune("endpoint", name, func(ctx context.Context) error {
			for _, id := range ids {
				if err := p.c.DeleteDeployment(ctx, id); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for _, name := range slices.Sorted(maps.Keys(p.credentials)) {
		if _, ok := p.s.Connections[name]; ok || !p.credentials[name].owned() {
			continue
		}
		// LiteLLM would delete it anyway and leave those models broken.
		if user := p.unownedUser(name); user != "" && p.opts.Prune {
			p.errs = append(p.errs, fmt.Errorf(
				"can't prune connection %q: model %q, which wasn't created by kindling, uses it in LiteLLM", name, user))
			continue
		}
		prune("connection", name, func(ctx context.Context) error { return p.c.DeleteCredential(ctx, name) })
	}
}

// unownedUser names a model that uses a credential but isn't kindling's.
func (p *planner) unownedUser(credential string) string {
	for _, name := range slices.Sorted(maps.Keys(p.endpoints)) {
		for _, d := range p.endpoints[name] {
			if !d.owned() && d.Params.Credential == credential {
				return name
			}
		}
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
