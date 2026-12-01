package litellm

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/siromivel/kindling/internal/spec"
)

// noAPIKey is stored for connections without a key. Without one, LiteLLM's
// OpenAI client refuses to make requests; local servers ignore it.
const noAPIKey = "kindling-no-api-key"

// credential_info fields kindling sets.
const (
	infoManagedBy   = "managed_by"
	infoProvider    = "custom_llm_provider" // LiteLLM's own, shown in its UI
	infoFingerprint = "kindling_key_fingerprint"
)

// provider is the LiteLLM provider for a connection, which prefixes the model
// names of its deployments.
func provider(c spec.Connection) string {
	switch c.Type {
	case spec.OpenAICompatible, "ollama":
		// kindling reaches Ollama through its OpenAI-compatible API, too.
		return "openai"
	}
	return c.Type
}

func apiKey(c spec.Connection) string {
	if c.APIKey == "" {
		return noAPIKey
	}
	return c.APIKey
}

// apiBase is the connection's base URL as LiteLLM expects it. Like other
// connections', Anthropic base URLs in kindling.yaml include /v1, but LiteLLM
// appends /v1/messages to its own.
func apiBase(c spec.Connection) string {
	base := strings.TrimRight(c.EffectiveBaseURL(), "/")
	if c.Type == "anthropic" {
		base = strings.TrimSuffix(base, "/v1")
	}
	return base
}

// maskValue mirrors how LiteLLM masks credentials it returns
// (litellm_logging.get_masked_values).
func maskValue(v string) string {
	if len(v) <= 4 {
		return "*****"
	}
	return v[:2] + "****" + v[len(v)-2:]
}

// fingerprint is a salted hash of an API key, stored next to the credential.
// LiteLLM's masks show only 4 characters, and keys from one provider share the
// first two, so masks alone would miss some changed keys.
func fingerprint(key string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	return fingerprintWith(salt, key)
}

func fingerprintWith(salt []byte, key string) string {
	sum := sha256.Sum256(append(salt[:len(salt):len(salt)], key...))
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(sum[:])
}

func fingerprintMatches(fp, key string) bool {
	saltHex, _, _ := strings.Cut(fp, ":")
	salt, err := hex.DecodeString(saltHex)
	return err == nil && fp == fingerprintWith(salt, key)
}
