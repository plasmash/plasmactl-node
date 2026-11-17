package provision

import (
	"testing"

	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A platform chooses its mechanism with metal_provider, and the value every
// plasmactl v1 platform already carries keeps working.
func TestProviderRouting(t *testing.T) {
	assert.Equal(t, provisioner.EngineDedibox, provisioner.EngineKindFor("scaleway"),
		"every v1 platform says metal_provider: scaleway and every one of those machines is a Dedibox")
	assert.Equal(t, provisioner.EngineTofu, provisioner.EngineKindFor("elastic_metal"))
	assert.Equal(t, provisioner.EngineTofu, provisioner.EngineKindFor("ovh"))
}

func TestCheckPlanIsAdditive_AllowsAdds(t *testing.T) {
	require.NoError(t, checkPlanIsAdditive(&provisioner.PlanSummary{Adds: 3}))
	require.NoError(t, checkPlanIsAdditive(&provisioner.PlanSummary{}))
	require.NoError(t, checkPlanIsAdditive(&provisioner.PlanSummary{Adds: 1, Changes: 2}))
}

// The important half: a plan that would remove a machine stops the command.
// It is not offered for confirmation, because the cause is a mismatch between
// the node files and reality, not a decision the operator meant to take.
func TestCheckPlanIsAdditive_RefusesDestroysAndReplaces(t *testing.T) {
	for name, sum := range map[string]*provisioner.PlanSummary{
		"one destroy":  {Destroys: 1},
		"one replace":  {Replaces: 1},
		"both":         {Adds: 2, Destroys: 1, Replaces: 3},
		"replace only": {Adds: 5, Replaces: 1},
	} {
		err := checkPlanIsAdditive(sum)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "refusing to provision", name)
		assert.Contains(t, err.Error(), "provider_metadata.server_id", name,
			"the message must say where to look")
	}
}

func TestCheckPlanIsAdditive_NilSummary(t *testing.T) {
	require.Error(t, checkPlanIsAdditive(nil))
}

// A bare-metal node file has to carry both MACs, or os_flatcar cannot build
// the VLAN stack: the private interface is identified by MAC, not by name.
func TestNodeFromServer_CarriesBothMACs(t *testing.T) {
	server := provisioner.ServerOutput{
		Hostname:   "example-prod-control-004",
		PublicIP:   "203.0.113.19",
		PublicMAC:  "a0:00:00:00:00:01",
		PrivateMAC: "a0:00:00:00:00:02",
		ServerID:   "160001",
		Zone:       "fr-par-1",
		Region:     "DC2",
		Machine:    "Pro-4-L",
		Pool:       "control",
		Provider:   "scaleway",
	}
	pool := provisioner.PoolSpec{
		Name:  "control",
		Zones: []string{"platform.foundation.cluster.control", "platform.foundation.storage.kv"},
	}

	n := nodeFromServer(server, pool, "192.168.0.11")

	assert.Equal(t, "example-prod-control-004", n.Hostname)
	assert.Equal(t, "203.0.113.19", n.Network.PublicIP)
	assert.Equal(t, "192.168.0.11", n.Network.PrivateIP)
	assert.Equal(t, "a0:00:00:00:00:01", n.Network.PublicMAC)
	assert.Equal(t, "a0:00:00:00:00:02", n.Network.PrivateMAC)
	assert.Equal(t, "160001", n.ProviderMetadata.ServerID,
		"the server id is what every later adoption is matched on")
	assert.Equal(t, "Pro-4-L", n.Machine)

	// Zones come from the pool, not from the provider: the provider knows
	// what it sold, the platform knows what the machine is for.
	assert.Equal(t, pool.Zones, n.Zones)
	for _, z := range pool.Zones {
		assert.Equal(t, "true", n.K8sLabels[z], "zone %q must become a label", z)
	}
}

// A cloud VM has no physical NICs. The node file must simply omit the MACs
// rather than carry empty strings that look like a provider failure.
func TestNodeFromServer_NoMACsOnACloudVM(t *testing.T) {
	n := nodeFromServer(
		provisioner.ServerOutput{Hostname: "h", PublicIP: "1.2.3.4", ServerID: "i-1"},
		provisioner.PoolSpec{Name: "p", Zones: []string{"z"}},
		"10.0.0.2",
	)
	assert.Empty(t, n.Network.PublicMAC)
	assert.Empty(t, n.Network.PrivateMAC)
}
