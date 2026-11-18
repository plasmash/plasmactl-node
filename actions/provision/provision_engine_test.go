package provision

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/plasmash/plasmactl-node/pkg/node"

	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A platform chooses its mechanism with metal_provider, and the value every
// plasmactl v1 platform already carries keeps working.
func TestProviderRouting(t *testing.T) {
	assert.Equal(t, provisioner.EngineDedibox, provisioner.EngineKindFor("scaleway"),
		"every v1 platform says metal_provider: scaleway and every one of those machines is a Dedibox")
	assert.Equal(t, provisioner.EngineDedibox, provisioner.EngineKindFor("scaleway_dedibox"))
	assert.Equal(t, provisioner.EngineTofu, provisioner.EngineKindFor("scaleway_elastic_metal"))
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

// Re-running node:provision on an adopted platform must not renumber it.
//
// Dedibox private addressing is RPN, so the provider reports no private IP.
// Allocating a fresh one for a machine that already has one would change the
// address of a running node — and every etcd endpoint, every entry in
// machine_hosts and the private VIP are derived from those addresses.
func TestResolvePrivateIP_KeepsTheAddressANodeAlreadyHas(t *testing.T) {
	prev := &node.Node{Network: node.Network{PrivateIP: "192.168.0.4"}}

	got, err := resolvePrivateIP(provisioner.ServerOutput{}, prev, nil)
	require.NoError(t, err)
	assert.Equal(t, "192.168.0.4", got,
		"an adopted node keeps its private IP; allocating a new one renumbers a live platform")
}

func TestResolvePrivateIP_PrefersWhatTheProviderReports(t *testing.T) {
	prev := &node.Node{Network: node.Network{PrivateIP: "192.168.0.4"}}
	got, err := resolvePrivateIP(
		provisioner.ServerOutput{PrivateIP: "10.1.2.3"}, prev, nil)
	require.NoError(t, err)
	assert.Equal(t, "10.1.2.3", got)
}

// What no provider reports must survive a rewrite. disks is the one that
// would hurt most: storage_cluster_disk_count is summed from it, so losing it
// tells Ceph the cluster has no disks.
func TestMergePreserved_KeepsWhatTheProviderCannotKnow(t *testing.T) {
	prev := &node.Node{
		Zones:   []string{"platform.foundation.storage.kv"},
		Machine: "Pro-4-L",
		Disks:   []string{"/dev/nvme0n1", "/dev/nvme1n1", "/dev/nvme2n1"},
		Labels:  map[string]string{"rack": "A1"},
		Network: node.Network{
			PrivateIP:     "192.168.0.4",
			FailoverIP:    "203.0.113.90",
			PublicMAC:     "a0:00:00:00:00:01",
			PrivateMAC:    "a0:00:00:00:00:02",
			PublicGateway: "203.0.113.11",
			PublicPrefix:  24,
		},
		ProviderMetadata: node.ProviderMetadata{ServerID: "1234567"},
	}

	// What a provider that reports only an address and an id would give us.
	fresh := nodeFromServer(
		provisioner.ServerOutput{Hostname: "example-prod-1234567-control", PublicIP: "203.0.113.19"},
		provisioner.PoolSpec{Name: "storage", Zones: nil},
		"192.168.0.4",
	)
	mergePreserved(fresh, prev)

	assert.Equal(t, prev.Disks, fresh.Disks, "disks drive storage_cluster_disk_count")
	assert.Equal(t, prev.Labels, fresh.Labels)
	assert.Equal(t, "203.0.113.90", fresh.Network.FailoverIP)
	assert.Equal(t, "a0:00:00:00:00:01", fresh.Network.PublicMAC)
	assert.Equal(t, "a0:00:00:00:00:02", fresh.Network.PrivateMAC)
	assert.Equal(t, "203.0.113.11", fresh.Network.PublicGateway)
	assert.Equal(t, 24, fresh.Network.PublicPrefix)
	assert.Equal(t, "1234567", fresh.ProviderMetadata.ServerID)
	assert.Equal(t, "Pro-4-L", fresh.Machine)

	// Zones fall back to the file when the pool does not carry them, and the
	// k8s labels are rebuilt from them.
	assert.Equal(t, prev.Zones, fresh.Zones)
	assert.Equal(t, "true", fresh.K8sLabels["platform.foundation.storage.kv"])

	// And what the provider DOES know still wins.
	assert.Equal(t, "203.0.113.19", fresh.Network.PublicIP)
}

// A genuinely new machine has no previous file, and merging must cope with
// that rather than panic.
func TestMergePreserved_NoPreviousFile(t *testing.T) {
	fresh := nodeFromServer(
		provisioner.ServerOutput{Hostname: "h", PublicIP: "1.2.3.4"},
		provisioner.PoolSpec{Name: "p", Zones: []string{"z"}},
		"10.0.0.2",
	)
	mergePreserved(fresh, nil)
	assert.Equal(t, "1.2.3.4", fresh.Network.PublicIP)
	assert.Empty(t, fresh.Disks)
}

func TestLoadExistingNode(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "n1.yaml"),
		[]byte("hostname: n1\nnetwork:\n  private_ip: 192.168.0.9\ndisks:\n  - /dev/sda\n"), 0o644))

	got := loadExistingNode(dir, "n1")
	require.NotNil(t, got)
	assert.Equal(t, "192.168.0.9", got.Network.PrivateIP)
	assert.Equal(t, []string{"/dev/sda"}, got.Disks)

	assert.Nil(t, loadExistingNode(dir, "absent"), "a missing file is not an error")
	assert.Nil(t, loadExistingNode(dir, ""), "an empty hostname is not a file")
}
