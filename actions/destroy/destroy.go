package destroy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/launchrctl/keyring"
	"github.com/launchrctl/launchr/pkg/action"
	"github.com/plasmash/plasmactl-node/actions/provision"
	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/plasmash/plasmactl-platform/pkg/schema"
	"gopkg.in/yaml.v3"
)

// DestroyResult is the structured output for node:destroy
type DestroyResult struct {
	Name         string   `json:"name"`
	NodesRemoved []string `json:"nodes_removed,omitempty"`
	Success      bool     `json:"success"`
}

// Destroy implements the node:destroy command
type Destroy struct {
	action.WithLogger
	action.WithTerm

	Keyring   keyring.Keyring
	Name      string
	Force     bool
	KeepNodes bool

	result *DestroyResult
}

// Result returns the structured result for JSON output
func (d *Destroy) Result() any {
	return d.result
}

// Execute runs the node:destroy action
func (d *Destroy) Execute() error {
	d.result = &DestroyResult{Name: d.Name}

	platformDir := filepath.Join("platforms", d.Name)
	platformFile := filepath.Join(platformDir, "platform.yaml")
	nodesDir := filepath.Join(platformDir, "nodes")

	// Check if environment exists
	if _, err := os.Stat(platformDir); os.IsNotExist(err) {
		return fmt.Errorf("environment %q not found", d.Name)
	}

	// Read platform.yaml
	platformData, err := os.ReadFile(platformFile)
	if err != nil {
		return fmt.Errorf("failed to read platform.yaml: %w", err)
	}

	var platform schema.Platform
	if err := yaml.Unmarshal(platformData, &platform); err != nil {
		return fmt.Errorf("failed to parse platform.yaml: %w", err)
	}

	// Check if provider is manual
	if platform.Infrastructure.MetalProvider == "manual" {
		d.Term().Warning().Println("Cannot destroy infrastructure for manual provider")
		d.Term().Info().Println("Remove node files manually if needed")
		return nil
	}

	// Dedibox is not driven by Terraform, so `tofu destroy` here would run
	// against an empty state: it would destroy nothing and report success,
	// while the machines kept billing. Refuse instead of lying.
	//
	// Releasing a Dedibox is a resiliation, not a teardown, and the
	// provisioner deliberately has no delete call: a provisioner that cannot
	// delete cannot delete by accident.
	if provisioner.EngineKindFor(platform.Infrastructure.MetalProvider) == provisioner.EngineDedibox {
		return fmt.Errorf(
			"node:destroy does not support Dedibox (metal_provider %q).\n"+
				"Dedibox servers are released by cancelling their subscription, which this "+
				"tool will not do on your behalf. Do it in the Scaleway console, then remove "+
				"the node files",
			platform.Infrastructure.MetalProvider)
	}

	// Confirm destruction
	if !d.Force {
		d.Term().Warning().Printfln("This will DESTROY all infrastructure for environment %q", d.Name)
		d.Term().Warning().Println("This action cannot be undone!")
		// TODO: Add interactive confirmation
		d.Term().Info().Println("Use --force to skip this confirmation")
		return fmt.Errorf("destruction cancelled - use --force to proceed")
	}

	d.Term().Warning().Printfln("Destroying infrastructure for environment %q", d.Name)

	ctx := context.Background()

	// The config node:provision builds, for the reason BuildProviderConfig
	// gives: a destroy needs the import blocks that only a rendered HCL
	// carries, or it runs against an empty state and destroys nothing.
	// ImportOnly keeps generation to what already exists - a teardown creates
	// nothing on its way to deleting everything.
	p := &provision.Provision{Keyring: d.Keyring, Name: d.Name}
	p.SetLogger(d.Log())
	p.SetTerm(d.Term())
	config, err := p.BuildProviderConfig(ctx, nodesDir, platform, provision.PoolsToSpecs(platform.Pools))
	if err != nil {
		return err
	}
	config.ImportOnly = true

	// Nothing to adopt means nothing to destroy. Refuse rather than report a
	// success that deletes the node files of machines which keep running -
	// the same reasoning the Dedibox guard above gives, for the same reason.
	if len(config.ExistingNodes) == 0 {
		return fmt.Errorf(
			"no node file under %s carries an importable identity, so OpenTofu has nothing "+
				"to adopt and would destroy nothing while reporting success. Node files left "+
				"untouched",
			nodesDir)
	}

	// Create provisioner manager
	mgr, err := provisioner.NewManager(d.Name, false, true)
	if err != nil {
		return fmt.Errorf("failed to create provisioner: %w", err)
	}
	defer func() {
		if cerr := mgr.Close(); cerr != nil {
			d.Log().Warn("failed to clean up provisioner state", "error", cerr)
		}
	}()

	// Adopt first. The engine wipes state before every run, so the resources
	// have to be imported into a fresh state before anything can be destroyed.
	d.Term().Info().Printfln("Adopting %d existing node(s) into state...", len(config.ExistingNodes))
	if err := mgr.CleanState(); err != nil {
		return fmt.Errorf("failed to clean provisioning state: %w", err)
	}
	if err := mgr.GenerateHCL(config); err != nil {
		return fmt.Errorf("failed to generate HCL: %w", err)
	}
	if err := mgr.Init(ctx); err != nil {
		return fmt.Errorf("provisioner init failed: %w", err)
	}

	// CHECK ONE: can this be destroyed at all?
	//
	// OpenTofu evaluates an import block at PLAN time, so a plan against an
	// identity the hypervisor does not know fails without touching anything.
	// That makes a plan the pre-flight: it answers "is what the node file
	// names actually there" for free, and it answers it before the node file
	// can be deleted.
	//
	// Why it matters more than it looks: the node file is the ONLY record of
	// how to reach a machine. Destroying nothing and then deleting the file
	// leaves a running domain that no plasmactl verb can address any more -
	// not destroy, not join without its uuid - and the only way back is virsh
	// by hand. Measured 2026-12-21.
	if _, err := mgr.Plan(ctx); err != nil {
		return fmt.Errorf(
			"refusing to destroy: something a node file under %s points at cannot be "+
				"resolved on the hypervisor, so there is nothing to adopt and a destroy "+
				"would delete node files while their machines keep running. The error "+
				"below NAMES the resource that failed - read it before reading this, "+
				"because a destroy adopts the domain AND each of its volumes, and any one "+
				"of them is enough to stop here:\n"+
				"  - a VOLUME, typically the ignition one: the node predates the current "+
				"provisioning template and its pool holds the older layout. Measured "+
				"2026-12-21 on a node still carrying a cloud-init seed.iso.\n"+
				"  - the DOMAIN: its server_id is stale, the machine having been replaced "+
				"and carrying a new uuid, which `node:join <uuid>` adopts.\n"+
				"  - everything: the machine is already gone and the node files can be "+
				"removed by hand.\n"+
				"Node files left untouched: %w",
			nodesDir, err)
	}

	if err := mgr.Apply(ctx); err != nil {
		return fmt.Errorf("failed to adopt existing infrastructure: %w", err)
	}

	// Destroy
	d.Term().Info().Println("Destroying infrastructure...")
	if err := mgr.Destroy(ctx); err != nil {
		return fmt.Errorf("provisioner destroy failed: %w", err)
	}

	// CHECK TWO: did it actually go?
	//
	// Destroy returning nil says the engine thinks it succeeded, not that the
	// machine is gone - and until this was added, that was the whole of the
	// evidence behind "Infrastructure destroyed" and the deletion of every
	// node file that followed.
	//
	// The check re-renders the same import blocks against a wiped state and
	// plans. Note the INVERTED reading, which is the part worth saying out
	// loud: a plan that FAILS is the good outcome, because it means the
	// identity no longer resolves. A plan that succeeds means the object is
	// still there and the engine was wrong.
	//
	// Read-only on purpose: plan, never apply. A teardown that has already
	// run should not be able to create anything on its way to proving it ran.
	if err := d.verifyGone(ctx, mgr, config); err != nil {
		return err
	}

	d.Term().Success().Println("Infrastructure destroyed")
	d.result.Success = true

	// Remove node files unless --keep-nodes
	if !d.KeepNodes {
		entries, err := os.ReadDir(nodesDir)
		if err == nil {
			for _, entry := range entries {
				if entry.Name() == ".gitkeep" {
					continue
				}
				nodePath := filepath.Join(nodesDir, entry.Name())
				if err := os.Remove(nodePath); err != nil {
					d.Log().Warn("Failed to remove node file", "file", nodePath, "error", err)
				} else {
					d.result.NodesRemoved = append(d.result.NodesRemoved, entry.Name())
					d.Term().Info().Printfln("Removed: %s", nodePath)
				}
			}
		}
		d.Term().Info().Println("Node files removed")
	} else {
		d.Term().Info().Println("Node files kept (--keep-nodes)")
	}

	return nil
}

// verifyGone re-plans the import blocks for everything the destroy was meant to
// remove and reports an error if any of them still resolves. See CHECK TWO for
// why a planning failure is the success case here.
func (d *Destroy) verifyGone(ctx context.Context, mgr *provisioner.Manager, config provisioner.ProviderConfig) error {
	d.Term().Info().Println("Checking the infrastructure is really gone...")

	if err := mgr.CleanState(); err != nil {
		return fmt.Errorf("could not wipe state before verifying the destroy: %w", err)
	}
	if err := mgr.GenerateHCL(config); err != nil {
		return fmt.Errorf("could not render the import blocks used to verify the destroy: %w", err)
	}
	if err := mgr.Init(ctx); err != nil {
		return fmt.Errorf("could not initialise the provisioner to verify the destroy: %w", err)
	}

	if _, err := mgr.Plan(ctx); err != nil {
		// The identity does not resolve any more: that is what gone looks like.
		d.Log().Debug("post-destroy import no longer resolves, which is the expected outcome", "error", err)
		d.Term().Info().Println("  \u2713 nothing answers to the destroyed identities any more")
		return nil
	}

	return fmt.Errorf(
		"destroy reported success but the infrastructure still answers: the identities the " +
			"node files declare STILL import cleanly, so at least one machine is running. " +
			"Node files left untouched - deleting them would leave a domain no plasmactl " +
			"verb can reach. Inspect the hypervisor before retrying")
}
