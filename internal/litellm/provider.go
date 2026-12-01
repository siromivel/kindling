package litellm

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"slices"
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

// fingerprintIterations is OWASP's recommendation for PBKDF2-HMAC-SHA256.
const fingerprintIterations = 600_000

// fingerprint is a slow, salted hash of an API key, stored next to the
// credential. LiteLLM's masks show only 4 characters, and keys from one
// provider share the first two, so masks alone would miss some changed keys.
//
// LiteLLM encrypts credentials but not their info, so the hash also depends on
// the master key, which isn't in the database: a copy of the database isn't
// enough to guess keys with. A new master key makes every key look changed, and
// the next apply re-sends them.
func fingerprint(masterKey, key string) (string, error) {
	salt := make([]byte, 16)
	rand.Read(salt)
	return fingerprintWith(salt, masterKey, key)
}

func fingerprintWith(salt []byte, masterKey, key string) (string, error) {
	sum, err := pbkdf2.Key(sha256.New, key, slices.Concat(salt, []byte(masterKey)), fingerprintIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(sum), nil
}

func fingerprintMatches(fp, masterKey, key string) bool {
	saltHex, _, _ := strings.Cut(fp, ":")
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := fingerprintWith(salt, masterKey, key)
	return err == nil && fp == want
}
