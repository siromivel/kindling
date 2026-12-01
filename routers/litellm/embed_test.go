package litellmrouter

import (
	"fmt"
	"regexp"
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
					Ports       []string
				}
			}
			if err := yaml.Unmarshal(Files.Compose(opts), &c); err != nil {
				t.Fatal(err)
			}
			for name, svc := range c.Services {
				for _, arg := range svc.Command {
					if strings.Contains(arg, "PASSWORD") || strings.Contains(arg, "_KEY") {
						t.Errorf("%s: secret on the command line: %s", name, arg)
					}
				}
				for _, p := range svc.Ports {
					if !strings.Contains(p, "_BIND:-127.0.0.1}:") {
						t.Errorf("%s: port %s isn't loopback by default", name, p)
					}
				}
			}
			env := c.Services["litellm"].Environment
			for _, key := range []string{"LITELLM_MASTER_KEY", "LITELLM_SALT_KEY"} {
				if !strings.HasPrefix(env[key], "${"+key+":?") {
					t.Errorf("litellm: %s = %q, want it required from .env", key, env[key])
				}
			}
		})
	}
}

// Without :?, compose starts with an empty value when .env lacks a setting.
func TestEnvExampleCoversCompose(t *testing.T) {
	compose := string(Files.Compose(routers.ComposeOptions{Edge: true, PII: true}))
	for _, m := range regexp.MustCompile(`[^$]\$\{([A-Z_]+)`).FindAllStringSubmatch(compose, -1) {
		if !strings.Contains("\n"+string(Files.EnvExample), "\n"+m[1]+"=") {
			t.Errorf("env.example has no %s", m[1])
		}
	}
}
