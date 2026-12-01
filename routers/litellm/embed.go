// Package litellmrouter holds the files `kindling init` writes for a LiteLLM router.
package litellmrouter

import (
	_ "embed"

	"github.com/siromivel/kindling/routers"
)

var (
	//go:embed docker-compose.yaml.tmpl
	composeTemplate string
	//go:embed env.example
	envExample []byte
	//go:embed kindling.yaml
	starter []byte
)

var Files = routers.New(routers.Files{
	Starter:    starter,
	EnvExample: envExample,
	Secrets: []routers.Secret{
		{Key: "POSTGRES_PASSWORD"},
		{Key: "LITELLM_MASTER_KEY", Prefix: "sk-"}, // LiteLLM requires the prefix
		{Key: "LITELLM_SALT_KEY"},
	},
	Service:    "litellm",
	ServiceURL: "http://litellm:4000",
}, composeTemplate)
