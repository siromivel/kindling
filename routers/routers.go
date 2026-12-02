// Package routers renders the files `kindling init` writes. Each router's
// files live in a subpackage.
package routers

import (
	"bytes"
	_ "embed"
	"text/template"
)

//go:embed edge.yaml.tmpl
var edgeTemplate string

//go:embed postgres.yaml.tmpl
var postgresTemplate string

// Files holds what `kindling init` writes for one router.
type Files struct {
	// Starter is the first kindling.yaml, and EnvExample the .env template.
	Starter, EnvExample []byte
	// Secrets are the EnvExample settings to fill with random values.
	Secrets []Secret
	// Service is the router's compose service, and ServiceURL its URL as seen
	// from other services.
	Service, ServiceURL string

	compose *template.Template
}

// Secret is a generated setting. Some routers require a prefix on theirs.
type Secret struct{ Key, Prefix string }

// ComposeOptions selects the optional services in docker-compose.yaml.
type ComposeOptions struct {
	// Edge adds the edge (`kindling serve`), for a middleware section.
	Edge bool
	// PII adds Presidio, for a pii stage.
	PII bool
}

// New returns f with its compose template, which can use the shared
// "postgres", "edge" and "edge-header" templates. It panics on a malformed template.
func New(f Files, composeTemplate string) *Files {
	f.compose = template.Must(template.New("docker-compose.yaml").Parse(composeTemplate))
	template.Must(f.compose.New("edge.yaml").Parse(edgeTemplate))
	template.Must(f.compose.New("postgres.yaml").Parse(postgresTemplate))
	return &f
}

// Compose renders docker-compose.yaml.
func (f *Files) Compose(opts ComposeOptions) []byte {
	var buf bytes.Buffer
	err := f.compose.Execute(&buf, struct {
		ComposeOptions
		RouterService, RouterURL string
	}{opts, f.Service, f.ServiceURL})
	if err != nil {
		panic(err) // the templates are fixed; tests render every combination
	}
	return buf.Bytes()
}
