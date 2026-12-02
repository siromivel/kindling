// Package mlflowrouter holds the files `kindling init` writes for an MLflow router.
package mlflowrouter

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
	Secrets:    []routers.Secret{{Key: "POSTGRES_PASSWORD"}, {Key: "MLFLOW_CRYPTO_KEK_PASSPHRASE"}},
	Service:    "mlflow",
	ServiceURL: "http://mlflow:${MLFLOW_PORT:-5050}",
}, composeTemplate)
