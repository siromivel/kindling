package mlflowrouter

import (
	"strings"
	"testing"

	"github.com/siromivel/kindling/routers"
	"go.yaml.in/yaml/v3"
)

// The store URI holds the Postgres password, so it can't be a flag.
func TestComposeStoreURI(t *testing.T) {
	var c struct {
		Services map[string]struct{ Environment map[string]string }
	}
	if err := yaml.Unmarshal(Files.Compose(routers.ComposeOptions{}), &c); err != nil {
		t.Fatal(err)
	}
	if uri := c.Services["mlflow"].Environment["MLFLOW_BACKEND_STORE_URI"]; !strings.Contains(uri, "${POSTGRES_PASSWORD}") {
		t.Errorf("mlflow: MLFLOW_BACKEND_STORE_URI = %q, want the Postgres URI", uri)
	}
}
