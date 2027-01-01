// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package axbackend

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
)

// GatewayCredentialPlaceholder is pushed into a task sandbox instead of a real
// API key or GitHub token when AX Gateway egress credential injection is active.
const GatewayCredentialPlaceholder = "ax-gateway-placeholder"

// CredentialSecretRef names a Kubernetes Secret key resolved by Agent Substrate's
// bundled k8s.io egress credential provider (ate-secret://k8s.io/default/<ns>/<secret>/<key>).
type CredentialSecretRef struct {
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Secret    string `yaml:"secret" json:"secret"`
	Key       string `yaml:"key" json:"key"`
}

// URI returns the Agent Substrate ate-secret:// URI for this Secret reference,
// or "" if either Secret or Key is empty.
func (r CredentialSecretRef) URI(defaultNamespace string) string {
	sec, key := strings.TrimSpace(r.Secret), strings.TrimSpace(r.Key)
	if sec == "" || key == "" {
		return ""
	}
	ns := cmp.Or(strings.TrimSpace(r.Namespace), strings.TrimSpace(defaultNamespace), DefaultAXNamespace)
	return fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", ns, sec, key)
}

type gatewayCredentialTarget struct {
	Host   string
	Header string
	Prefix string
}

var gatewayCredentialTargets = map[string]gatewayCredentialTarget{
	"gemini":     {Host: "generativelanguage.googleapis.com", Header: "x-goog-api-key"},
	"openrouter": {Host: "openrouter.ai", Header: "Authorization", Prefix: "Bearer "},
	"deepseek":   {Host: "api.deepseek.com", Header: "Authorization", Prefix: "Bearer "},
	"nvidia":     {Host: "integrate.api.nvidia.com", Header: "Authorization", Prefix: "Bearer "},
	"codex":      {Host: "api.openai.com", Header: "Authorization", Prefix: "Bearer "},
	"github":     {Host: "api.github.com", Header: "Authorization", Prefix: "Bearer "},
	"github_git": {Host: "github.com", Header: "Authorization", Prefix: "Basic "},
}

// ParseCredentialSecretsEnv parses comma-separated "<name>=[<namespace>/]<secret>/<key>"
// entries from GLUE_AX_CREDENTIAL_SECRETS.
func ParseCredentialSecretsEnv(raw string) map[string]CredentialSecretRef {
	out := map[string]CredentialSecretRef{}
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, spec, ok := strings.Cut(entry, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		spec = strings.TrimSpace(spec)
		if !ok || name == "" || spec == "" {
			continue
		}
		parts := strings.Split(spec, "/")
		var ref CredentialSecretRef
		switch len(parts) {
		case 2:
			ref = CredentialSecretRef{Secret: strings.TrimSpace(parts[0]), Key: strings.TrimSpace(parts[1])}
		case 3:
			ref = CredentialSecretRef{Namespace: strings.TrimSpace(parts[0]), Secret: strings.TrimSpace(parts[1]), Key: strings.TrimSpace(parts[2])}
		default:
			continue
		}
		if ref.Secret != "" && ref.Key != "" {
			out[name] = ref
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateCredentialSecrets ensures every credential name maps to a supported
// AX Gateway egress target and has non-empty Secret and Key fields.
func ValidateCredentialSecrets(secrets map[string]CredentialSecretRef) error {
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		norm := strings.ToLower(strings.TrimSpace(name))
		ref := secrets[name]
		if _, ok := gatewayCredentialTargets[norm]; !ok {
			return fmt.Errorf("axbackend: unknown credential secret %q (supported: %s)", name, strings.Join(slices.Sorted(maps.Keys(gatewayCredentialTargets)), ", "))
		}
		if strings.TrimSpace(ref.Secret) == "" || strings.TrimSpace(ref.Key) == "" {
			return fmt.Errorf("axbackend: credential secret %q requires non-empty secret and key", name)
		}
	}
	return nil
}

func (b *Backend) credentialSecrets() map[string]CredentialSecretRef {
	merged := map[string]CredentialSecretRef{}
	for k, v := range ParseCredentialSecretsEnv(envOr("GLUE_AX_CREDENTIAL_SECRETS")) {
		merged[k] = v
	}
	for k, v := range b.opts.CredentialSecrets {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" {
			merged[k] = v
		}
	}
	return merged
}

func (b *Backend) egressRules() []*ateapipb.EgressRule {
	axNS := cmp.Or(strings.TrimSpace(b.opts.Connect.AXNamespace), envOr("AX_SYSTEM_NAMESPACE"), DefaultAXNamespace)
	secrets := b.credentialSecrets()
	var rules []*ateapipb.EgressRule
	intercepted := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		target, ok := gatewayCredentialTargets[name]
		if !ok {
			continue
		}
		uri := secrets[name].URI(axNS)
		if uri == "" {
			continue
		}
		rules = append(rules, &ateapipb.EgressRule{
			Https: &ateapipb.HttpsRule{
				Hostnames: []string{target.Host},
				Effects: &ateapipb.HttpRuleEffects{
					ReplaceHeaders: []*ateapipb.CredentialHeader{{
						Header:        target.Header,
						Prefix:        target.Prefix,
						CredentialUri: uri,
					}},
				},
			},
		})
		intercepted[strings.ToLower(target.Host)] = true
	}
	var passthrough []string
	seen := map[string]bool{}
	for _, host := range b.opts.EgressHosts {
		h := strings.ToLower(strings.TrimSpace(host))
		if h == "" || intercepted[h] || seen[h] {
			continue
		}
		seen[h] = true
		passthrough = append(passthrough, h)
	}
	if len(passthrough) > 0 {
		rules = append(rules, &ateapipb.EgressRule{
			TlsPassthrough: &ateapipb.TlsPassthroughRule{
				Hostnames: passthrough,
				Ports:     &ateapipb.Ports{Numbers: []int32{443}},
			},
		})
	}
	return rules
}
