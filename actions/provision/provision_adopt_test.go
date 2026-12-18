package provision

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The zone sets of a real plasmactl v1 platform (a private plasmactl v1 platform),
// recovered from the hand-written `tags:` table in its v1 cluster
// configuration. Two pools that differ by one zone are two different machines.
var (
	controlZones = []string{"platform.foundation.cluster.control"}
	ingressZones = []string{
		"platform.foundation.network.ingress",
		"platform.interaction.communication.mail",
	}
)

func prodPools() []provisioner.PoolSpec {
	return []provisioner.PoolSpec{
		{Name: "control", Zones: controlZones, Machine: "EM-A410R-NVME", Count: 3},
		{Name: "ingress", Zones: ingressZones, Machine: "EM-A410R-NVME", Count: 1},
	}
}

func writeNode(t *testing.T, dir, name, serverID string, zones []string) {
	t.Helper()
	body := "hostname: " + name + "\nzones:\n"
	for _, z := range zones {
		body += "    - " + z + "\n"
	}
	body += "machine: example-prod\nnetwork:\n    public_ip: 203.0.113.1\n"
	if serverID != "" {
		body += "provider_metadata:\n    server_id: \"" + serverID + "\"\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o644))
}

// TestScanExistingNodes_PoolComesFromZones is the whole point. These are real
// v1 hostnames: the name says "bastion" and "cognition", the zones say
// otherwise, and the zones are right. Parsing <env>-<pool>-NNN out of the name
// would place two of these three in a pool they do not belong to - or, since
// the names do not fit that shape at all, drop all three.
func TestScanExistingNodes_PoolComesFromZones(t *testing.T) {
	dir := t.TempDir()
	writeNode(t, dir, "example-prod-1234567-control", "1234567", controlZones)
	writeNode(t, dir, "example-prod-1234568-bastion", "1234568", ingressZones)
	writeNode(t, dir, "example-dev-1234575-cognition", "1234575", controlZones)

	p := &Provision{Name: "example-prod"}
	got, err := p.scanExistingNodes(dir, prodPools())
	require.NoError(t, err)
	require.Len(t, got, 3)

	byID := map[string]provisioner.ExistingNode{}
	for _, n := range got {
		byID[n.ImportID] = n
	}
	assert.Equal(t, "control", byID["1234567"].Pool)
	assert.Equal(t, "ingress", byID["1234568"].Pool, "named bastion, zoned ingress")
	assert.Equal(t, "control", byID["1234575"].Pool, "named cognition, zoned control")

	// The hostname is carried through: it is what the operator, the inventory
	// and the node files already use, and the template writes it back out.
	assert.Equal(t, "example-prod-1234568-bastion", byID["1234568"].Hostname)
}

// TestScanExistingNodes_IndexIsStable: the index decides which TF address an
// import block adopts, so it must not move when a file is renamed or the
// directory is read in another order.
func TestScanExistingNodes_IndexIsStable(t *testing.T) {
	first := t.TempDir()
	writeNode(t, first, "aaa-first", "1234571", controlZones)
	writeNode(t, first, "bbb-second", "1234567", controlZones)
	writeNode(t, first, "ccc-third", "1234569", controlZones)

	second := t.TempDir()
	writeNode(t, second, "zzz-renamed", "1234571", controlZones)
	writeNode(t, second, "mmm-renamed", "1234567", controlZones)
	writeNode(t, second, "aaa-renamed", "1234569", controlZones)

	p := &Provision{Name: "example-prod"}
	a, err := p.scanExistingNodes(first, prodPools())
	require.NoError(t, err)
	b, err := p.scanExistingNodes(second, prodPools())
	require.NoError(t, err)

	idx := func(ns []provisioner.ExistingNode) map[string]int {
		m := map[string]int{}
		for _, n := range ns {
			m[n.ImportID] = n.Index
		}
		return m
	}
	assert.Equal(t, idx(a), idx(b), "the index follows the server id, not the filename")
	assert.Equal(t, 0, idx(a)["1234567"], "sorted by server id within the pool")
}

// TestScanExistingNodes_UnplaceableNodeIsRefused: a machine that exists and
// cannot be placed must stop the run. Skipping it removes its import block,
// and terraform then plans to create a replacement for a server that is up.
func TestScanExistingNodes_UnplaceableNodeIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeNode(t, dir, "example-prod-1234567-control", "1234567", controlZones)
	writeNode(t, dir, "example-prod-999999-orphan", "999999",
		[]string{"platform.cognition.data"}) // no pool has this zone set

	p := &Provision{Name: "example-prod"}
	_, err := p.scanExistingNodes(dir, prodPools())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "999999")
	assert.Contains(t, err.Error(), "matches no pool")
}

// TestScanExistingNodes_NoServerIDIsPassedOver: a node file without a server id
// has not been provisioned yet. That is a different case from one that cannot
// be placed, and it must not stop the run.
func TestScanExistingNodes_NoServerIDIsPassedOver(t *testing.T) {
	dir := t.TempDir()
	writeNode(t, dir, "example-prod-1234567-control", "1234567", controlZones)
	writeNode(t, dir, "example-prod-pending-control", "", controlZones)

	p := &Provision{Name: "example-prod"}
	got, err := p.scanExistingNodes(dir, prodPools())
	require.NoError(t, err)
	assert.Len(t, got, 1, "only the provisioned one is adopted")
}
