package proxy

import "testing"

// TestListenerOwnersIndexKeysPortAndScheme pins the index built once per
// config: a listener is found by the host it owns and by the port and scheme
// it is bound to, and one bound to neither is found for every request. Before
// the index, a request scanned every listener of every Gateway on the plane.
func TestListenerOwnersIndexKeysPortAndScheme(t *testing.T) {
	t.Parallel()

	owners := compileListenerOwners(map[string][]Listener{
		"infra/gw": {
			{Hostname: "*.example.com", Port: 80, Scheme: "http"},
			{Hostname: "*.example.com", Port: 8080, Scheme: "http"},
			{Hostname: "abc.example.com", Port: 443, Scheme: "https"},
			{Hostname: "any.example.com"},
		},
	})

	cases := []struct {
		name   string
		host   string
		port   int32
		scheme string
		want   int
	}{
		{"wildcard on its own port", "bar.example.com", 80, "http", 3},
		{"wildcard on the other port", "bar.example.com", 8080, "http", 3},
		{"wildcard on a port no listener binds", "bar.example.com", 9999, "http", -1},
		{"wildcard on another scheme", "bar.example.com", 80, "https", -1},
		{"exact on its own port", "abc.example.com", 443, "https", exactHostnameSpecificity},
		{"exact outranked only on its own port", "abc.example.com", 80, "http", 3},
		{"a listener bound to no port or scheme", "any.example.com", 1234, "tcp", exactHostnameSpecificity},
		{"nothing matches", "other.test", 80, "http", -1},
	}

	for _, testCase := range cases {
		if got := owners.maxSpecificity(testCase.host, testCase.port, testCase.scheme); got != testCase.want {
			t.Errorf("%s: maxSpecificity(%q, %d, %q) = %d, want %d",
				testCase.name, testCase.host, testCase.port, testCase.scheme, got, testCase.want)
		}
	}
}
