package provision

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/launchrctl/keyring"
	"github.com/launchrctl/launchr/pkg/action"
	"github.com/plasmash/plasmactl-auth/pkg/auth"
	"github.com/plasmash/plasmactl-node/internal/allocator"
	"github.com/plasmash/plasmactl-node/pkg/node"
	"github.com/plasmash/plasmactl-platform/pkg/dns"
	"github.com/plasmash/plasmactl-platform/pkg/graph"
	"github.com/plasmash/plasmactl-platform/pkg/provisioner"
	"github.com/plasmash/plasmactl-platform/pkg/schema"
	"gopkg.in/yaml.v3"
)

// ProvisionedNode represents a provisioned node in the result
type ProvisionedNode struct {
	Hostname  string `json:"hostname"`
	PublicIP  string `json:"public_ip"`
	PrivateIP string `json:"private_ip"`
	Pool      string `json:"pool"`
}

// ProvisionResult is the structured output for node:provision
type ProvisionResult struct {
	Name     string            `json:"name"`
	Provider string            `json:"provider"`
	Nodes    []ProvisionedNode `json:"nodes"`
	DryRun   bool              `json:"dry_run"`
}

// Provision implements the node:provision command
type Provision struct {
	action.WithLogger
	action.WithTerm

	Keyring     keyring.Keyring
	Name        string
	DryRun      bool
	AutoApprove bool

	result *ProvisionResult
}

// Result returns the structured result for JSON output
func (p *Provision) Result() any {
	return p.result
}

// Execute runs the node:provision action
func (p *Provision) Execute() error {
	platformDir := filepath.Join("platforms", p.Name)
	platformFile := filepath.Join(platformDir, "platform.yaml")
	nodesDir := filepath.Join(platformDir, "nodes")

	// Check if environment exists
	if _, err := os.Stat(platformDir); os.IsNotExist(err) {
		return fmt.Errorf("environment %q not found", p.Name)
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

	// Read pools from platform.yaml
	if len(platform.Pools) == 0 {
		return fmt.Errorf("no pools configured (run: plasmactl platform:size %s --suggest)", p.Name)
	}

	pools := PoolsToSpecs(platform.Pools)

	// Initialize result
	p.result = &ProvisionResult{
		Name:     p.Name,
		Provider: platform.Infrastructure.MetalProvider,
		DryRun:   p.DryRun,
	}

	p.Term().Info().Printfln("Provisioning environment %q with provider %q", p.Name, platform.Infrastructure.MetalProvider)

	// Provider-specific provisioning
	switch platform.Infrastructure.MetalProvider {
	case "manual":
		return fmt.Errorf("cannot provision with manual provider - use node:add to add nodes manually")
	default:
		return p.provisionInfra(nodesDir, platform, pools)
	}
}

// PoolsToSpecs converts platform.yaml pools to PoolSpecs.
func PoolsToSpecs(pools map[string]schema.Pool) []provisioner.PoolSpec {
	var specs []provisioner.PoolSpec
	for name, pool := range pools {
		specs = append(specs, provisioner.PoolSpec{
			Name:    name,
			Zones:   pool.Zones,
			Machine: pool.Machine,
			Count:   pool.Count,
			// Declared facts, for providers that cannot discover them. On
			// libvirt a domain with a static address has no DHCP lease, so
			// nothing reports its address, and a failover IP is bound to a
			// MAC before the domain exists.
			MAC: pool.MAC,
			IP:  pool.IP,
		})
	}
	return specs
}

// resolveAPIToken resolves the API token from platform config, using keyring if templated
func (p *Provision) resolveAPIToken(platform schema.Platform) (string, error) {
	apiToken := platform.Infrastructure.API.Token
	if apiToken == "" {
		return "", nil
	}

	if strings.HasPrefix(apiToken, "{{ .keyring.") {
		provider := platform.Infrastructure.MetalProvider
		token, err := p.Keyring.GetForURL(provider)
		if err != nil {
			return "", fmt.Errorf("failed to get API token from keyring for %s: %w", provider, err)
		}
		return token.Password, nil
	}

	return apiToken, nil
}

// resolveProvisionCreds dispatches by platform.yaml schema shape: the new
// 2-field credentials route through plasmactl-auth, while legacy single-token
// configurations continue to use the keyring directly.
func resolveProvisionCreds(ctx context.Context, platform schema.Platform, platformDir string, k keyring.Keyring) (provisioner.ProviderConfig, error) {
	api := platform.Infrastructure.API
	switch {
	case api.ClientID != "" || api.AccessKey != "":
		creds, err := auth.Resolve(ctx, k, platformDir, platform.Infrastructure.MetalProvider)
		if err != nil {
			return provisioner.ProviderConfig{}, err
		}
		return provisioner.ProviderConfig{
			OVHClientID:       creds.OVHClientID,
			OVHClientSecret:   creds.OVHClientSecret,
			OVHEndpoint:       creds.OVHEndpoint,
			ScalewayAccessKey: creds.ScalewayAccessKey,
			ScalewaySecretKey: creds.ScalewaySecretKey,
		}, nil
	case api.Token != "":
		tmpP := &Provision{Keyring: k}
		tok, err := tmpP.resolveAPIToken(platform)
		if err != nil {
			return provisioner.ProviderConfig{}, err
		}
		return provisioner.ProviderConfig{APIToken: tok}, nil
	case platform.Infrastructure.MetalProvider == "libvirt":
		// libvirt is a hypervisor, not a vendor: the whole connection is the
		// URI, which infrastructure.zone carries, and there is no account to
		// authenticate against. Without this case a correctly configured
		// libvirt platform stops at "no credentials configured for platform",
		// which is the one thing it can never have.
		return provisioner.ProviderConfig{}, nil
	default:
		return provisioner.ProviderConfig{}, fmt.Errorf("no credentials configured for platform %q", platform.Name)
	}
}

// provisionInfra provisions infrastructure using OpenTofu with the registered provider template
// BuildProviderConfig assembles the ProviderConfig for this platform: it
// resolves credentials and scans the node files for the resources the rendered
// HCL must import.
//
// Exported because node:destroy needs exactly the config node:provision
// builds. Destroying is not the mirror image of provisioning here: the engine
// wipes OpenTofu state before every run and rebuilds it from the import blocks
// the rendered HCL carries - removeStateFiles says the state "is recomputed
// from provider APIs + import blocks on every run" - while `tofu destroy` does
// not honour import blocks at all. So a destroy that never renders HCL and
// never applies it runs against an EMPTY state: it destroys nothing and
// reports success, which is the one thing a teardown must never do. Measured
// on a libvirt platform on 2026-12-18, where the domain kept running while its
// node file was deleted.
func (p *Provision) BuildProviderConfig(ctx context.Context, nodesDir string, platform schema.Platform, pools []provisioner.PoolSpec) (provisioner.ProviderConfig, error) {
	platformDir := filepath.Join("platforms", p.Name)
	credsConfig, err := resolveProvisionCreds(ctx, platform, platformDir, p.Keyring)
	if err != nil {
		return provisioner.ProviderConfig{}, err
	}

	existingNodes, err := p.scanExistingNodes(nodesDir, pools)
	if err != nil {
		return provisioner.ProviderConfig{}, err
	}
	if len(existingNodes) > 0 {
		p.Term().Info().Printfln("Found %d existing nodes to import", len(existingNodes))
	}

	return provisioner.ProviderConfig{
		EnvName:           p.Name,
		Pools:             pools,
		Provider:          platform.Infrastructure.MetalProvider,
		APIToken:          credsConfig.APIToken,
		OVHClientID:       credsConfig.OVHClientID,
		OVHClientSecret:   credsConfig.OVHClientSecret,
		OVHEndpoint:       credsConfig.OVHEndpoint,
		ScalewayAccessKey: credsConfig.ScalewayAccessKey,
		ScalewaySecretKey: credsConfig.ScalewaySecretKey,
		Zone:              platform.Infrastructure.Zone,
		Region:            platform.Infrastructure.Region,
		ProjectID:         platform.Infrastructure.ProjectID,
		Image:             platform.Infrastructure.Image,
		SSHKeyID:          platform.Infrastructure.SSHKeyID,
		ExistingNodes:     existingNodes,
		// Hypervisor providers: a storage pool the host already has, and the
		// bridge or network a domain attaches to. Neither is created by the
		// provisioner - see schema.Infrastructure.
		Pool:      platform.Infrastructure.Pool,
		Interface: platform.Infrastructure.Interface,
	}, nil
}

func (p *Provision) provisionInfra(nodesDir string, platform schema.Platform, pools []provisioner.PoolSpec) error {
	ctx := context.Background()

	config, err := p.BuildProviderConfig(ctx, nodesDir, platform, pools)
	if err != nil {
		return err
	}

	// One port, two engines: OpenTofu for providers that have real Terraform
	// resources, the Dedibox API for Dedibox, which has none. The action does
	// not branch on provider — see provisioner.EngineKindFor.
	kind := provisioner.EngineKindFor(config.Provider)
	mgr, err := provisioner.NewEngine(p.Name, config, p.DryRun, p.AutoApprove)
	if err != nil {
		return fmt.Errorf("failed to create provisioner: %w", err)
	}
	defer func() {
		if cerr := mgr.Close(); cerr != nil {
			p.Log().Warn("failed to clean up provisioner state", "error", cerr)
		}
	}()

	p.Term().Info().Printfln("Preparing (%s)...", kind)
	if err := mgr.Prepare(ctx, config); err != nil {
		return err
	}
	if wd := mgr.WorkDir(); wd != "" {
		p.Term().Info().Printfln("Generated: %s/main.tf", wd)
	}

	p.Term().Info().Println("Planning changes...")
	sum, err := mgr.Plan(ctx)
	if err != nil {
		return fmt.Errorf("provisioner plan failed: %w", err)
	}

	if text, terr := mgr.PlanText(ctx); terr == nil && text != "" {
		p.Term().Info().Println(text)
	} else if terr != nil {
		p.Log().Warn("could not render the plan text", "error", terr)
	}

	if err := checkPlanIsAdditive(sum); err != nil {
		for _, d := range sum.Deletes {
			p.Term().Error().Printfln("  would DESTROY %s", d.Address)
		}
		for _, r := range sum.Replacements {
			p.Term().Error().Printfln("  would REPLACE %s", r.Address)
		}
		return err
	}

	if sum.Adds == 0 && sum.Changes == 0 {
		p.Term().Info().Println("No changes needed")
		return nil
	}

	if p.DryRun {
		p.Term().Warning().Println("Dry run - skipping apply")
		if wd := mgr.WorkDir(); wd != "" {
			p.Term().Info().Printfln("Review the plan at: %s", wd)
		}
		return nil
	}

	// Confirm if not auto-approve
	if !p.AutoApprove {
		p.Term().Warning().Printfln("This will provision %d machine(s) and incur costs", sum.Adds)
		p.Term().Warning().Print("Do you want to apply these changes? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			p.Term().Info().Println("Aborted.")
			return nil
		}
	}

	// Apply
	p.Term().Info().Println("Applying changes...")
	if err := mgr.Apply(ctx); err != nil {
		return fmt.Errorf("provisioner apply failed: %w", err)
	}

	// Get outputs and generate node files
	p.Term().Info().Println("Generating node files...")
	servers, err := mgr.Outputs(ctx)
	if err != nil {
		return fmt.Errorf("failed to get provisioning outputs: %w", err)
	}

	// Build pool lookup by name for zone resolution
	poolsByName := make(map[string]provisioner.PoolSpec)
	for _, pool := range pools {
		poolsByName[pool.Name] = pool
	}

	// Create IP allocator for private IPs (used when provider doesn't supply them)
	ipAlloc, err := allocator.NewIPAllocator(platform.Networking.PrivateNetwork, nodesDir)
	if err != nil {
		return fmt.Errorf("failed to create IP allocator: %w", err)
	}

	// Ensure nodes directory exists
	if err := os.MkdirAll(nodesDir, 0755); err != nil {
		return fmt.Errorf("failed to create nodes directory: %w", err)
	}

	// Generate node files
	for _, server := range servers {
		// An adopted node already has a file, and that file holds things no
		// provider reports: its disks, its resources, its labels, and above
		// all its private IP. Read it before writing over it.
		prev := loadExistingNode(nodesDir, server.Hostname)

		privateIP, perr := resolvePrivateIP(server, prev, ipAlloc)
		if perr != nil {
			return perr
		}

		// Resolve zone list from pool
		pool := poolsByName[server.Pool]

		n := nodeFromServer(server, pool, privateIP)
		mergePreserved(n, prev)

		nodeFile := filepath.Join(nodesDir, server.Hostname+".yaml")
		data, err := yaml.Marshal(n)
		if err != nil {
			return fmt.Errorf("failed to marshal node %s: %w", server.Hostname, err)
		}

		if err := os.WriteFile(nodeFile, data, 0644); err != nil {
			return fmt.Errorf("failed to write node file %s: %w", nodeFile, err)
		}

		// Add to result
		p.result.Nodes = append(p.result.Nodes, ProvisionedNode{
			Hostname:  server.Hostname,
			PublicIP:  server.PublicIP,
			PrivateIP: privateIP,
			Pool:      server.Pool,
		})

		p.Term().Success().Printfln("Created node: %s (%s) [pool: %s]", server.Hostname, server.PublicIP, server.Pool)
	}

	p.Term().Success().Printfln("Provisioned %d nodes across %d pools", len(servers), len(pools))

	// Show what components will be deployed
	p.showProvisionImpact(pools)

	// Configure DNS records using provisioned IPs
	if platform.DNS.Provider != "" && platform.DNS.Provider != "manual" {
		p.configureDNS(ctx, platform, servers)
	}

	return nil
}

// configureDNS sets up DNS records using provisioned server IPs.
// Failure is non-fatal - infrastructure is already provisioned.
func (p *Provision) configureDNS(ctx context.Context, platform schema.Platform, servers []provisioner.ServerOutput) {
	p.Term().Println()
	p.Term().Info().Println("Configuring DNS records...")

	// Find ingress IPs from provisioned servers
	var webIP, mailIP string
	for _, s := range servers {
		if strings.Contains(s.Pool, "ingress") {
			if s.FailoverIP != "" {
				webIP = s.FailoverIP
				mailIP = s.FailoverIP
			} else {
				webIP = s.PublicIP
				mailIP = s.PublicIP
			}
		}
	}

	if webIP == "" && mailIP == "" {
		p.Term().Info().Println("  No ingress nodes provisioned, skipping DNS")
		return
	}

	// Resolve DNS credentials from keyring (dual-shape: legacy token or new OVH 2-field)
	platformDir := filepath.Join("platforms", p.Name)
	dnsCreds, err := resolveDNSCredsV2(ctx, platform, platformDir, p.Keyring)
	if err != nil {
		p.Term().Warning().Printfln("  DNS skipped: %v", err)
		return
	}

	zone := platform.DNS.Zone
	if zone == "" {
		zone = dns.DeriveZone(platform.DNS.Domain)
	}

	config := dns.Config{
		Provider:        platform.DNS.Provider,
		APIToken:        dnsCreds.Token,
		APIUsername:     dnsCreds.Username,
		OVHClientID:     dnsCreds.OVHClientID,
		OVHClientSecret: dnsCreds.OVHClientSecret,
		OVHEndpoint:     dnsCreds.OVHEndpoint,
		Domain:          platform.DNS.Domain,
		Zone:            zone,
		Subdomain:       dns.DeriveSubdomain(platform.DNS.Domain, zone),
		Region:          platform.DNS.Region,
		WebIP:           webIP,
		MailIP:          mailIP,
		DKIMSelector:    "default",
		DKIMKey:         platform.DNS.DKIMKey,
	}

	dnsManager, err := dns.NewManager(p.Name)
	if err != nil {
		p.Term().Warning().Printfln("  DNS failed: %v", err)
		return
	}

	if err := dnsManager.GenerateHCL(config); err != nil {
		p.Term().Warning().Printfln("  DNS generation failed: %v", err)
		return
	}

	p.Term().Info().Printfln("  Generated: %s/main.tf", dnsManager.GetWorkDir())

	if p.DryRun {
		p.Term().Info().Println("  DNS dry run - skipping apply")
		return
	}

	if err := dnsManager.Apply(ctx); err != nil {
		p.Term().Warning().Printfln("  DNS apply failed: %v", err)
		p.Term().Warning().Println("  You can re-run provisioning to retry DNS setup")
		return
	}

	p.Term().Success().Println("DNS records configured")
	if webIP != "" {
		p.Term().Info().Printfln("  A / *.A → %s", webIP)
	}
	if mailIP != "" {
		p.Term().Info().Printfln("  MX / SPF → %s", mailIP)
	}
}

// resolveDNSCredentials resolves DNS credentials (username + token/password) from keyring
func (p *Provision) resolveDNSCredentials(platform schema.Platform) (username, token string, err error) {
	if p.Keyring == nil {
		return "", "", fmt.Errorf("keyring not available")
	}

	cred, err := p.Keyring.GetForURL(platform.DNS.Provider)
	if err != nil {
		if platform.DNS.Provider == platform.Infrastructure.MetalProvider {
			cred, err = p.Keyring.GetForURL(platform.Infrastructure.MetalProvider)
			if err != nil {
				return "", "", fmt.Errorf("no credentials for %s (run: plasmactl keyring:login %s)", platform.DNS.Provider, platform.DNS.Provider)
			}
			return cred.Username, cred.Password, nil
		}
		return "", "", fmt.Errorf("no DNS credentials for %s (run: plasmactl keyring:login %s)", platform.DNS.Provider, platform.DNS.Provider)
	}
	return cred.Username, cred.Password, nil
}

// DNSCreds is the credential bundle passed into dns.Config fields.
// Legacy single-token providers (cloudflare, gandi, inwx, ovh-token-shape)
// populate Token + optionally Username. New 2-field OVH populates
// OVHClientID/OVHClientSecret/OVHEndpoint. Scaleway DNS isn't supported in v1.
type DNSCreds struct {
	Token    string
	Username string

	// New OVH 2-field
	OVHClientID     string
	OVHClientSecret string
	OVHEndpoint     string // "ovh-eu" / "ovh-ca" / "ovh-us"
}

// resolveDNSCredsV2 dispatches by DNS schema shape. New shape only meaningful
// only for ovh; other DNS providers (cloudflare/gandi/inwx) keep the legacy form.
func resolveDNSCredsV2(ctx context.Context, platform schema.Platform, platformDir string, k keyring.Keyring) (DNSCreds, error) {
	dnsApi := platform.DNS.API
	switch {
	case dnsApi.ClientID != "" || dnsApi.AccessKey != "":
		if platform.DNS.Provider != "ovh" {
			return DNSCreds{}, fmt.Errorf("dns: 2-field schema only supported for ovh in v1 (got %q)", platform.DNS.Provider)
		}
		creds, err := auth.Resolve(ctx, k, platformDir, "ovh")
		if err != nil {
			return DNSCreds{}, err
		}
		return DNSCreds{
			OVHClientID:     creds.OVHClientID,
			OVHClientSecret: creds.OVHClientSecret,
			OVHEndpoint:     creds.OVHEndpoint,
		}, nil
	case dnsApi.Token != "":
		tmpP := &Provision{Keyring: k}
		username, token, err := tmpP.resolveDNSCredentials(platform)
		if err != nil {
			return DNSCreds{}, err
		}
		return DNSCreds{Token: token, Username: username}, nil
	default:
		return DNSCreds{}, fmt.Errorf("no DNS credentials configured")
	}
}

// scanExistingNodes reads node YAML files from nodesDir and builds ExistingNode
// entries for the machines that already exist, so TF import blocks adopt them
// instead of ordering replacements.
//
// The pool comes from the node's zones, never from its hostname. A platform
// created under plasmactl v1 named its machines by hand, and the name does not
// agree with the pool: a private v1 platform has example-prod-1234568-bastion in a pool
// whose zones are ingress and mail, and example-dev-1234575-cognition on
// cluster.control. actions/join already matches on zones; this used to parse
// <envName>-<pool>-NNN and drop whatever did not fit the shape.
//
// And a node carrying a server id that cannot be placed is REFUSED, not
// skipped. Dropping one silently removes it from ExistingNodes, which removes
// its import block, which makes terraform plan to create a replacement for a
// machine that is running. A node with no server id is a different case - it
// has not been provisioned yet - and is reported and passed over.
func (p *Provision) scanExistingNodes(nodesDir string, pools []provisioner.PoolSpec) ([]provisioner.ExistingNode, error) {
	entries, err := os.ReadDir(nodesDir)
	if err != nil {
		return nil, nil
	}

	var existing []provisioner.ExistingNode
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") || entry.Name() == ".gitkeep" {
			continue
		}

		n, err := node.Load(filepath.Join(nodesDir, entry.Name()))
		if err != nil {
			p.Log().Debug("Skipping unreadable node file", "file", entry.Name(), "error", err)
			continue
		}

		// Only import nodes that have a provider server ID
		if n.ProviderMetadata.ServerID == "" {
			p.Term().Warning().Printfln(
				"%s has no provider_metadata.server_id and will not be adopted", entry.Name())
			continue
		}

		pool := poolForZones(n.Zones, pools)
		if pool == "" {
			return nil, fmt.Errorf(
				"%s (%s, server %s) matches no pool: its zones are %v. "+
					"It exists and cannot be placed, so provisioning would order a "+
					"replacement for it rather than adopt it",
				entry.Name(), n.Hostname, n.ProviderMetadata.ServerID, n.Zones)
		}

		existing = append(existing, provisioner.ExistingNode{
			Pool:     pool,
			ImportID: n.ProviderMetadata.ServerID,
			Hostname: n.Hostname,
		})
	}

	// Index is positional inside its pool and must not move between runs, or an
	// import block adopts a different machine than it did last time. Sorting on
	// the server id gives an order that does not depend on filenames, on the
	// directory, or on anything a human renamed. Same rule as actions/join.
	sort.Slice(existing, func(i, j int) bool {
		if existing[i].Pool != existing[j].Pool {
			return existing[i].Pool < existing[j].Pool
		}
		return existing[i].ImportID < existing[j].ImportID
	})
	seen := make(map[string]int, len(pools))
	for i := range existing {
		existing[i].Index = seen[existing[i].Pool]
		seen[existing[i].Pool]++
	}

	return existing, nil
}

// poolForZones returns the name of the pool whose zone set is exactly the
// node's, or "" when none is. Exact rather than subset: two pools differing by
// one zone are two different machines, and guessing between them is how an
// import adopts the wrong server.
func poolForZones(nodeZones []string, pools []provisioner.PoolSpec) string {
	nodeSet := make(map[string]bool, len(nodeZones))
	for _, z := range nodeZones {
		nodeSet[z] = true
	}
	for _, pool := range pools {
		if len(pool.Zones) != len(nodeSet) {
			continue
		}
		ok := true
		for _, z := range pool.Zones {
			if !nodeSet[z] {
				ok = false
				break
			}
		}
		if ok {
			return pool.Name
		}
	}
	return ""
}

// showProvisionImpact loads the platform graph and shows what components
// will be deployed on the provisioned zones.
func (p *Provision) showProvisionImpact(pools []provisioner.PoolSpec) {
	g, err := graph.Load()
	if err != nil {
		p.Log().Debug("Platform graph not available for impact display", "error", err)
		return
	}

	p.Term().Println()
	p.Term().Info().Println("Deployment impact:")

	for _, pool := range pools {
		p.Term().Info().Printfln("  Pool %q (%s x%d):", pool.Name, pool.Machine, pool.Count)
		for _, zone := range pool.Zones {
			gNode := g.Node(zone)
			if gNode == nil {
				p.Term().Warning().Printfln("    %s: not found in platform graph", zone)
				continue
			}

			attached := g.EdgesFrom(zone, "distributes")
			if len(attached) == 0 {
				p.Term().Info().Printfln("    %s: no components attached", zone)
				continue
			}

			p.Term().Info().Printfln("    %s:", zone)
			for _, e := range attached {
				p.Term().Printfln("      %s (%s)", e.To().Name, e.To().Kind)
			}
		}
	}
}

// checkPlanIsAdditive refuses a plan that would take something away.
//
// node:provision adds capacity. A destroy or a replace here does not mean
// "the user asked for less"; it means the inputs disagree with reality —
// typically a node file whose provider_metadata.server_id no longer matches a
// live machine. Asking for confirmation would be offering to break a running
// platform on a typo, so this stops instead. node:destroy exists for
// removals.
func checkPlanIsAdditive(sum *provisioner.PlanSummary) error {
	if sum == nil {
		return fmt.Errorf("provisioner returned no plan summary")
	}
	if sum.Destroys == 0 && sum.Replaces == 0 {
		return nil
	}
	return fmt.Errorf(
		"refusing to provision: the plan would destroy %d and replace %d existing resource(s).\n"+
			"That is never what adding capacity looks like. Check that every node file's "+
			"provider_metadata.server_id matches a live machine, then re-run",
		sum.Destroys, sum.Replaces)
}

// nodeFromServer maps one provisioned server onto a node file.
//
// The zones come from the pool rather than from the provider: the provider
// knows what it sold, the platform knows what the machine is for. Both MACs
// are carried because os_flatcar's networkd stack keys its VLAN on them, so a
// bare-metal node file without them cannot build its private network.
func nodeFromServer(server provisioner.ServerOutput, pool provisioner.PoolSpec, privateIP string) *node.Node {
	n := &node.Node{
		Hostname: server.Hostname,
		Zones:    pool.Zones,
		Machine:  server.Machine,
		Network: node.Network{
			PublicIP:   server.PublicIP,
			FailoverIP: server.FailoverIP,
			PrivateIP:  privateIP,
			PublicMAC:  server.PublicMAC,
			PrivateMAC: server.PrivateMAC,
		},
		ProviderMetadata: node.ProviderMetadata{
			// Provider was dropped here while ServerOutput has carried it all
			// along, so a libvirt node file said WHAT it was made of and never
			// WHO made it - and a reader could not tell a libvirt node from a
			// manual one without guessing from the shape of server_id.
			Provider: server.Provider,
			ServerID: server.ServerID,
			Zone:     server.Zone,
			Region:   server.Region,
			Machine:  server.Machine,
		},
	}
	n.AddZoneLabels()
	return n
}

// loadExistingNode reads a node file if it is there. A missing or unreadable
// file is not an error: it means this machine is new, which is the common case
// for every node but an adopted one.
func loadExistingNode(nodesDir, hostname string) *node.Node {
	if hostname == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(nodesDir, hostname+".yaml"))
	if err != nil {
		return nil
	}
	var n node.Node
	if err := yaml.Unmarshal(data, &n); err != nil {
		return nil
	}
	return &n
}

// resolvePrivateIP decides a node's private address, in order:
//
//  1. what the provider reports, when it allocates private addressing itself;
//  2. what the node file already says — and this is the load-bearing one.
//     Dedibox private addressing is RPN, so the provider reports nothing, and
//     allocating a fresh address for a machine that already has one would
//     renumber a running node. Every etcd endpoint, every entry in
//     machine_hosts and the private VIP are derived from these addresses;
//  3. a new address from the CIDR, for a machine that is genuinely new.
func resolvePrivateIP(server provisioner.ServerOutput, prev *node.Node, alloc *allocator.IPAllocator) (string, error) {
	if server.PrivateIP != "" {
		return server.PrivateIP, nil
	}
	if prev != nil && prev.Network.PrivateIP != "" {
		return prev.Network.PrivateIP, nil
	}
	ip, err := alloc.Allocate()
	if err != nil {
		return "", fmt.Errorf("failed to allocate private IP: %w", err)
	}
	return ip, nil
}

// mergePreserved carries over the parts of an existing node file that no
// provider can report, so re-running node:provision on an adopted platform
// does not quietly drop them.
//
// disks is the one that would hurt most: storage_cluster_disk_count is summed
// from it, so losing it tells Ceph the cluster has no disks.
func mergePreserved(n *node.Node, prev *node.Node) {
	if n == nil || prev == nil {
		return
	}
	if len(n.Disks) == 0 {
		n.Disks = prev.Disks
	}
	if len(n.Labels) == 0 {
		n.Labels = prev.Labels
	}
	if n.Resources == (node.Resources{}) {
		n.Resources = prev.Resources
	}
	if n.Network.FailoverIP == "" {
		n.Network.FailoverIP = prev.Network.FailoverIP
	}
	if n.Network.PublicMAC == "" {
		n.Network.PublicMAC = prev.Network.PublicMAC
	}
	if n.Network.PrivateMAC == "" {
		n.Network.PrivateMAC = prev.Network.PrivateMAC
	}
	if n.Network.PublicIP == "" {
		n.Network.PublicIP = prev.Network.PublicIP
	}
	if n.Network.PublicGateway == "" {
		n.Network.PublicGateway = prev.Network.PublicGateway
	}
	if n.Network.PublicPrefix == 0 {
		n.Network.PublicPrefix = prev.Network.PublicPrefix
	}
	if len(n.Zones) == 0 {
		n.Zones = prev.Zones
		n.AddZoneLabels()
	}
	if n.Machine == "" {
		n.Machine = prev.Machine
	}
	if n.ProviderMetadata.ServerID == "" {
		n.ProviderMetadata.ServerID = prev.ProviderMetadata.ServerID
	}
}
