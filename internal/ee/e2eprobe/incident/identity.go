package incident

import "strings"

// Identity names the probe in every message, so probes that share one Slack
// channel can be told apart. Region is the operator's label for the
// deployment; Host is the API host it stands in for when no region is set.
type Identity struct {
	Region        string `json:"region,omitempty"`
	Host          string `json:"host,omitempty"`
	TenantID      string `json:"tenant_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
}

// Where is the region, else the API host.
func (id Identity) Where() string {
	if id.Region != "" {
		return id.Region
	}
	return id.Host
}

// Line names the tenant and environment that are known, ids in code so they
// copy cleanly out of Slack; empty when neither is.
func (id Identity) Line() string {
	var parts []string
	if id.TenantID != "" {
		parts = append(parts, "tenant `"+id.TenantID+"`")
	}
	if id.EnvironmentID != "" {
		parts = append(parts, "env `"+id.EnvironmentID+"`")
	}
	return strings.Join(parts, " · ")
}
