package mlflowrouter

import (
	"fmt"
	"strings"
	"testing"

	"github.com/siromivel/kindling/routers"
	"go.yaml.in/yaml/v3"
)

// Any local user can read a process's command line, so secrets must reach
// containers through their environment.
func TestComposeKeepsSecretsOffCommandLines(t *testing.T) {
	for _, opts := range []routers.ComposeOptions{{}, {Edge: true}, {Edge: true, PII: true}} {
		t.Run(fmt.Sprintf("%+v", opts), func(t *testing.T) {
			var c struct {
				Services map[string]struct {
					Command     []string
					Environment map[string]string
				}
			}
			if err := yaml.Unmarshal(Files.Compose(opts), &c); err != nil {
				t.Fatal(err)
			}
			for name, svc := range c.Services {
				for _, arg := range svc.Command {
					if strings.Contains(arg, "PASSWORD") || strings.Contains(arg, "PASSPHRASE") {
						t.Errorf("%s: secret on the command line: %s", name, arg)
					}
				}
			}
			if uri := c.Services["mlflow"].Environment["MLFLOW_BACKEND_STORE_URI"]; !strings.Contains(uri, "${POSTGRES_PASSWORD}") {
				t.Errorf("mlflow: MLFLOW_BACKEND_STORE_URI = %q, want the Postgres URI", uri)
			}
		})
	}
}
