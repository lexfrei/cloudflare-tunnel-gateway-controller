package docsdrift_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type schemaNode = map[string]any

// schemaChild walks keys from node, following a local "#/$defs/..." $ref at
// every step, so the checks below see the schema Helm validates against.
func schemaChild(t *testing.T, root, node schemaNode, keys ...string) schemaNode {
	t.Helper()

	node = resolveRef(t, root, node)

	for _, key := range keys {
		next, ok := node[key].(schemaNode)
		if !ok {
			t.Fatalf("schema has no object at %q", key)
		}

		node = resolveRef(t, root, next)
	}

	return node
}

func resolveRef(t *testing.T, root, node schemaNode) schemaNode {
	t.Helper()

	ref, ok := node["$ref"].(string)
	if !ok {
		return node
	}

	name, local := strings.CutPrefix(ref, "#/$defs/")
	defs, _ := root["$defs"].(schemaNode)

	def, found := defs[name].(schemaNode)
	if !local || !found {
		t.Fatalf("unresolvable $ref %q", ref)
	}

	return def
}

func closed(node schemaNode) bool {
	value, ok := node["additionalProperties"].(bool)

	return ok && !value
}

// hasPattern reports whether node carries a pattern of its own or in an allOf
// branch.
func hasPattern(node schemaNode) bool {
	if pattern, _ := node["pattern"].(string); pattern != "" {
		return true
	}

	branches, _ := node["allOf"].([]any)
	for _, branch := range branches {
		if sub, ok := branch.(schemaNode); ok && hasPattern(sub) {
			return true
		}
	}

	return false
}

// TestValuesSchemaNamespaceSelectorClosed pins the hostnameOwnershipPolicy
// schema as CLOSED: a typo like `matchlabels:` must fail helm lint/install,
// not silently turn the selector into match-all — which would police every
// namespace in the cluster (fail-closed everywhere, denying routes of other
// Gateway implementations too).
func TestValuesSchemaNamespaceSelectorClosed(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../charts/cloudflare-tunnel-gateway-controller/values.schema.json")
	if err != nil {
		t.Fatalf("reading values.schema.json: %v", err)
	}

	var root schemaNode

	err = json.Unmarshal(raw, &root)
	if err != nil {
		t.Fatalf("parsing values.schema.json: %v", err)
	}

	policy := schemaChild(t, root, root, "properties", "hostnameOwnershipPolicy")
	if !closed(policy) {
		t.Error("hostnameOwnershipPolicy must set additionalProperties: false")
	}

	selector := schemaChild(t, root, policy, "properties", "namespaceSelector")
	if !closed(selector) {
		t.Error("hostnameOwnershipPolicy.namespaceSelector must set additionalProperties: false — a key typo must not become match-all")
	}

	if !closed(schemaChild(t, root, selector, "properties", "matchExpressions", "items")) {
		t.Error("namespaceSelector.matchExpressions items must set additionalProperties: false")
	}

	// labelKey is interpolated into the rendered CEL expression: without a
	// qualified-name pattern, a value containing a quote produces uncompilable
	// CEL, which under failurePolicy=Fail denies EVERY route write in scope.
	if !hasPattern(schemaChild(t, root, policy, "properties", "labelKey")) {
		t.Error("hostnameOwnershipPolicy.labelKey must carry a qualified-name pattern — CEL-breaking characters in the key brick admission")
	}
}
