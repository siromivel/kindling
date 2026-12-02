package litellmrouter

import (
	"regexp"
	"strings"
	"testing"

	"github.com/siromivel/kindling/routers"
	"go.yaml.in/yaml/v3"
)

func TestComposeRequiresKeys(t *testing.T) {
	var c struct {
		Services map[string]struct{ Environment map[string]string }
	}
	if err := yaml.Unmarshal(Files.Compose(routers.ComposeOptions{}), &c); err != nil {
		t.Fatal(err)
	}
	env := c.Services["litellm"].Environment
	for _, key := range []string{"LITELLM_MASTER_KEY", "LITELLM_SALT_KEY"} {
		if !strings.HasPrefix(env[key], "${"+key+":?") {
			t.Errorf("litellm: %s = %q, want it required from .env", key, env[key])
		}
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
