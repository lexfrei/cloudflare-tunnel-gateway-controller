package tunnelownership_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

// TestExclusive pins which Gateways are alone on their tunnel: every claim
// with standing on a tunnel counts, whatever else keeps its Gateway from a
// data plane, while an unproven claim and the loser of the contest between
// namespaces do not.
func TestExclusive(t *testing.T) {
	t.Parallel()

	const (
		classTunnel = "11111111-1111-1111-1111-111111111111"
		tunnelX     = "22222222-2222-2222-2222-222222222222"
		tunnelY     = "33333333-3333-3333-3333-333333333333"
	)

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claim := func(key, namespace, tunnel string, age int, proof tunnelownership.Proof) tunnelownership.Claim {
		return tunnelownership.Claim{
			Key: key, Namespace: namespace, TunnelID: tunnel, UID: key,
			CreatedAt: base.Add(time.Duration(age) * time.Second), Proof: proof,
		}
	}

	verified := tunnelownership.ProofVerified

	tests := []struct {
		name          string
		allowShared   bool
		claims        []tunnelownership.Claim
		wantExclusive []string
	}{
		{
			name:          "single claim on its own tunnel",
			claims:        []tunnelownership.Claim{claim("a/gw", "a", tunnelX, 0, verified)},
			wantExclusive: []string{"a/gw"},
		},
		{
			name: "two Gateways of one namespace on one tunnel",
			claims: []tunnelownership.Claim{
				claim("a/gw", "a", tunnelX, 0, verified),
				claim("a/second", "a", tunnelX, 1, verified),
			},
		},
		{
			name: "separate tunnels stay exclusive",
			claims: []tunnelownership.Claim{
				claim("a/gw", "a", tunnelX, 0, verified),
				claim("a/second", "a", tunnelY, 1, verified),
			},
			wantExclusive: []string{"a/gw", "a/second"},
		},
		{
			name:        "class tunnel is never exclusive",
			allowShared: true,
			claims:      []tunnelownership.Claim{claim("a/gw", "a", classTunnel, 0, verified)},
		},
		{
			name: "loser of the contest between namespaces does not count",
			claims: []tunnelownership.Claim{
				claim("a/gw", "a", tunnelX, 0, verified),
				claim("b/gw", "b", tunnelX, 1, verified),
			},
			wantExclusive: []string{"a/gw"},
		},
		{
			name:        "sharing between namespaces allowed: neither is exclusive",
			allowShared: true,
			claims: []tunnelownership.Claim{
				claim("a/gw", "a", tunnelX, 0, verified),
				claim("b/gw", "b", tunnelX, 1, verified),
			},
		},
		{
			name: "unproven claim does not count",
			claims: []tunnelownership.Claim{
				claim("a/gw", "a", tunnelX, 0, verified),
				claim("a/forged", "a", tunnelX, 1, tunnelownership.ProofRefuted),
			},
			wantExclusive: []string{"a/gw"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rejected := tunnelownership.Arbitrate(classTunnel, tt.allowShared, tt.claims)
			exclusive := tunnelownership.Exclusive(classTunnel, tt.claims, rejected)

			var got []string

			for key, alone := range exclusive {
				if alone {
					got = append(got, key)
				}
			}

			assert.ElementsMatch(t, tt.wantExclusive, got)
		})
	}
}
