package pipeline

import (
	"slices"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/policy"
)

// CanUsePlan reports whether this workspace may use a subscription channel: a
// bound subscriber must be the caller, a channel bound to no one is open to the
// organization's members, and the workspace must allow external models.
func CanUsePlan(pc *policy.Context, owner, class string) bool {
	if owner != "" && OrgPrincipalID(pc.Tenant, pc.User) != owner {
		return false
	}
	return canUseDevice(pc, class) && (pc.OnBehalfOf == "" || pc.OnBehalfOf == pc.User) && slices.Contains(pc.AllowedGroups, "external-strong")
}
