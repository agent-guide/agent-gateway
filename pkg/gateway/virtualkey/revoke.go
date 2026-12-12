package virtualkey

import "slices"

// PreserveGrantRequirement applies the server's replacement rule. An
// omitted marker cannot turn a revoked key into an unrestricted one.
func (key *VirtualKey) PreserveGrantRequirement(current VirtualKey) {
	key.RouteGrantRequired = len(key.AllowedRouteIDs) == 0 && (current.RouteGrantRequired || key.RouteGrantRequired)
}

// RevokeRoutes removes matching grants without changing unrestricted keys.
// Empty allowlists normally grant all routes, so remember the loss of the
// last explicit grant independently of the administrator's disabled flag.
func (key *VirtualKey) RevokeRoutes(remove func(string) bool) bool {
	before := len(key.AllowedRouteIDs)
	key.AllowedRouteIDs = slices.DeleteFunc(key.AllowedRouteIDs, remove)
	if len(key.AllowedRouteIDs) == before {
		return false
	}
	if len(key.AllowedRouteIDs) == 0 {
		key.AllowedRouteIDs = nil
		key.Disabled = true
		key.RouteGrantRequired = true
	}
	return true
}
