package tunnelownership

// Exclusive reports, per claim key, whether the claiming Gateway is alone on
// its tunnel: its claim is not rejected, its tunnel is not the class tunnel,
// and no other claim with standing names the same tunnel. rejected is
// Arbitrate's result over the same claims.
//
// A claim counts toward its tunnel when it has standing and did not lose the
// contest between namespaces, whatever else keeps its Gateway from a data
// plane (a quota, a refused configuration): such a Gateway can gain a plane
// later without any change to the others, so counting it now makes the
// change visible when it is created.
func Exclusive(sharedTunnelID string, claims []Claim, rejected map[string]Rejection) map[string]bool {
	counts := make(map[string]int)

	for idx := range claims {
		if countsTowardTunnel(&claims[idx], rejected) {
			counts[claims[idx].TunnelID]++
		}
	}

	exclusive := make(map[string]bool, len(claims))

	for idx := range claims {
		claim := &claims[idx]
		_, refused := rejected[claim.Key]

		exclusive[claim.Key] = !refused && claim.TunnelID != "" && claim.TunnelID != sharedTunnelID &&
			counts[claim.TunnelID] == 1
	}

	return exclusive
}

// countsTowardTunnel reports a claim that makes its tunnel shared. Arbitrate
// rejects every claim without standing and every loser of the contest
// between namespaces, so an unrejected claim is exactly one that counts.
func countsTowardTunnel(claim *Claim, rejected map[string]Rejection) bool {
	_, refused := rejected[claim.Key]

	return claim.TunnelID != "" && !refused
}
