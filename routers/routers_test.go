package routers_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/siromivel/kindling/routers"
	litellmrouter "github.com/siromivel/kindling/routers/litellm"
	mlflowrouter "github.com/siromivel/kindling/routers/mlflow"
	"go.yaml.in/yaml/v3"
)

var all = map[string]*routers.Files{"litellm": litellmrouter.Files, "mlflow": mlflowrouter.Files}

// Any local user can read a process's command line, so secrets must reach
// containers through their environment. Ports are loopback only by default.
func TestComposeSafetyDefaults(t *testing.T) {
	for name, files := range all {
		for _, opts := range []routers.ComposeOptions{{}, {Edge: true}, {Edge: true, PII: true}} {
			t.Run(fmt.Sprintf("%s/%+v", name, opts), func(t *testing.T) {
				var c struct {
					Services map[string]struct {
						Command []string
						Ports   []string
					}
				}
				if err := yaml.Unmarshal(files.Compose(opts), &c); err != nil {
					t.Fatal(err)
				}
				for name, svc := range c.Services {
					for _, arg := range svc.Command {
						for _, s := range files.Secrets {
							if strings.Contains(arg, s.Key) {
								t.Errorf("%s: secret on the command line: %s", name, arg)
							}
						}
					}
					for _, p := range svc.Ports {
						if !strings.Contains(p, "_BIND:-127.0.0.1}:") {
							t.Errorf("%s: port %s isn't loopback by default", name, p)
						}
					}
				}
			})
		}
	}
}

// Images several routers use are pinned in each env.example.
func TestSharedImagesMatch(t *testing.T) {
	pins := map[string]string{}
	for name, files := range all {
		for _, m := range regexp.MustCompile(`(?m)^(\w+_IMAGE)=(.*)$`).FindAllStringSubmatch(string(files.EnvExample), -1) {
			if was, ok := pins[m[1]]; ok && was != m[2] {
				t.Errorf("%s: %s is %s, another router has %s", name, m[1], m[2], was)
			}
			pins[m[1]] = m[2]
		}
	}
}
