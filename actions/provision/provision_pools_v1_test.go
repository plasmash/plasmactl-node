package provision

import (
	"sort"
	"testing"

	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stage 0 ter of the Scaleway test plan: can the three real plasmactl v1
// platforms be expressed as pools at all?
//
// poolForZones matches on set equality — a node joins a pool only if its zone
// set is exactly the pool's:
//
//	if len(pool.Zones) != len(nodeSet) { continue }
//
// On a v1 platform that is a strong constraint, because the zone sets were
// written by hand, one node at a time, and no two of them had to agree. These
// are the real sets, read from
// a private v1 platform/library/inventories/platform_nodes/configuration/*.yaml
// with the "platform" root stripped, as the converter does.
//
// The test exists to answer the question before anyone points a command at a
// production account: how many pools does each platform need, and does every
// node find one.

const (
	zControl = "platform.foundation.cluster.control"
	zIngress = "platform.foundation.network.ingress"
	zMail    = "platform.interaction.communication.mail"
	zTunnel  = "platform.interaction.operations.tunnel"
	zKV      = "platform.foundation.storage.kv"
	zCog     = "platform.cognition"
	zObserv  = "platform.interaction.observability"
)

// v1Node is one hand-written entry from a v1 tags table.
type v1Node struct {
	hostname string
	zones    []string
}

func exampleDevNodes() []v1Node {
	return []v1Node{
		{"example-dev-1234575-cognition", []string{zControl}},
		{"example-dev-1234576-control", []string{zControl}},
		{"example-dev-1234577-control", []string{zControl, zIngress, zMail}},
	}
}

func exampleProdNodes() []v1Node {
	return []v1Node{
		{"example-prod-1234567-control", []string{zControl, zKV}},
		{"example-prod-1234568-bastion", []string{zIngress, zMail, zTunnel, zKV}},
		{"example-prod-1234569-control", []string{zControl}},
		{"example-prod-1234570-node", []string{zKV}},
		{"example-prod-1234571-control", []string{zControl}},
	}
}

func exampleSandboxNodes() []v1Node {
	return []v1Node{
		{"example-sandbox-1234578-control", []string{zControl, zCog, zObserv}},
		{"example-sandbox-1234579-control", []string{zControl, zCog, zObserv}},
		{"example-sandbox-1234580-bastion", []string{zControl, zIngress}},
	}
}

// poolsForNodes is what someone writing platform.yaml for a v1 platform has to
// do by hand: one pool per distinct zone set, its Count the number of nodes
// sharing it. Reproduced here so the test proves the recipe, not a guess.
func poolsForNodes(nodes []v1Node, machine string) []provisioner.PoolSpec {
	type entry struct {
		zones []string
		count int
	}
	order := []string{}
	seen := map[string]*entry{}
	for _, n := range nodes {
		z := append([]string(nil), n.zones...)
		sort.Strings(z)
		key := ""
		for _, s := range z {
			key += s + "|"
		}
		if e, ok := seen[key]; ok {
			e.count++
			continue
		}
		seen[key] = &entry{zones: z, count: 1}
		order = append(order, key)
	}
	pools := make([]provisioner.PoolSpec, 0, len(order))
	for i, key := range order {
		e := seen[key]
		pools = append(pools, provisioner.PoolSpec{
			Name:    poolName(i),
			Zones:   e.zones,
			Machine: machine,
			Count:   e.count,
		})
	}
	return pools
}

func poolName(i int) string {
	return []string{"pool-a", "pool-b", "pool-c", "pool-d", "pool-e", "pool-f"}[i]
}

func TestV1Platforms_EveryNodeFindsItsPool(t *testing.T) {
	cases := map[string]struct {
		nodes     []v1Node
		wantPools int
	}{
		// 3 nodes, 2 distinct zone sets: two plain control, one that also
		// carries ingress and mail.
		"example-dev": {exampleDevNodes(), 2},
		// 5 nodes, 4 distinct zone sets. The bastion alone has four zones.
		// This is why a v1 platform needs pools of Count 1.
		"example-prod": {exampleProdNodes(), 4},
		// 3 nodes, 2 distinct sets.
		"example-sandbox": {exampleSandboxNodes(), 2},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pools := poolsForNodes(tc.nodes, "Pro-4-L")
			assert.Len(t, pools, tc.wantPools,
				"number of pools platform.yaml must declare")

			total := 0
			for _, p := range pools {
				total += p.Count
			}
			assert.Equal(t, len(tc.nodes), total,
				"the pools' counts must add up to the machines that exist")

			for _, n := range tc.nodes {
				got := poolForZones(n.zones, pools)
				require.NotEmpty(t, got,
					"node %q (zones %v) matches no pool — node:provision would stop",
					n.hostname, n.zones)
			}
		})
	}
}

// The failure mode this guards: a pool that lists a subset of a node's zones
// matches nothing. It is silent in the data — the names look right — and it
// used to end in a dropped node, which is how Terraform came to plan a
// replacement for a machine that was running.
func TestPoolForZones_SubsetDoesNotMatch(t *testing.T) {
	pools := []provisioner.PoolSpec{
		{Name: "control", Zones: []string{zControl}, Count: 1},
	}
	// The real example-prod-1234567-control carries control AND storage.kv.
	assert.Empty(t, poolForZones([]string{zControl, zKV}, pools),
		"a node with more zones than the pool must not be placed in it")
	assert.Equal(t, "control", poolForZones([]string{zControl}, pools))
}

// Order within the lists is irrelevant: the tags table was hand-written and
// its order is not meaningful.
func TestPoolForZones_OrderIndependent(t *testing.T) {
	pools := []provisioner.PoolSpec{
		{Name: "bastion", Zones: []string{zIngress, zMail, zTunnel, zKV}, Count: 1},
	}
	assert.Equal(t, "bastion", poolForZones([]string{zKV, zTunnel, zIngress, zMail}, pools))
}

// Two pools with the same zone set: the first wins, deterministically. Worth
// pinning, because it decides which offer an adopted node is costed against.
func TestPoolForZones_FirstMatchWins(t *testing.T) {
	pools := []provisioner.PoolSpec{
		{Name: "first", Zones: []string{zControl}, Count: 1},
		{Name: "second", Zones: []string{zControl}, Count: 1},
	}
	assert.Equal(t, "first", poolForZones([]string{zControl}, pools))
}
