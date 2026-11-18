#!/usr/bin/env python3
"""Convert a plasmactl v1 platform into v2 node files. Offline, read-only.

v1 has no node state to be backward-compatible with: the inventory plugin was
an API client (`online_net.py -u <api_uri> -t <api_token>`) and the provider's
API *was* the state. So adopting a v1 platform cannot mean reading its state -
it means discovering the machines and writing v2 node files.

Most of that discovery needs no API, because v1 wrote it down by hand:

  library/inventories/platform_nodes/configuration/<env>.yaml
      cluster:            the platform name
      tags: {hostname: [zone, ...]}      the hostname -> zones table
  platform/platform.yaml
      set_fact private_ip / private_network, guarded by
      `when: inventory_hostname == "<hostname>"`

and the Dedibox server id is inside the hostname itself: <env>-<ID>-<role>.

What is NOT recoverable offline, and is left empty for a later enrichment pass
against the provider: public_ip, disks, and the two MAC addresses. They are the
fields os_flatcar's VLAN stack is keyed on, so a node file from here is a draft,
not a finished one.

Deliberately NOT derived from the hostname: the zones. In a private v1 platform,
`example-dev-1234575-cognition` carries platform.foundation.cluster.control - the
role in the name and the zones disagree. The tags table is authoritative; the
name is not a schema.

Usage:
  v1_to_nodes.py <v1-repo> <env>            # print a summary
  v1_to_nodes.py <v1-repo> <env> --write <dir>
"""
import io, os, re, sys, yaml

HOSTNAME_ID = re.compile(r"^(?P<env>.+?)-(?P<sid>\d+)-(?P<role>[a-z0-9]+)$")


def load_config(repo, env):
    p = os.path.join(repo, "library/inventories/platform_nodes/configuration",
                     env + ".yaml")
    if not os.path.exists(p):
        sys.exit("no v1 cluster configuration at %s" % p)
    with io.open(p, encoding="utf-8") as f:
        return yaml.safe_load(f), p


def private_ips(repo):
    """hostname -> private_ip, from the set_fact tasks in platform/platform.yaml.

    Parsed as YAML rather than by regex: the file is a valid playbook, and a
    `when:` that stops matching the way a regex expects is exactly the kind of
    silent drop this whole exercise is trying to remove.
    """
    p = os.path.join(repo, "platform/platform.yaml")
    if not os.path.exists(p):
        return {}, p
    with io.open(p, encoding="utf-8") as f:
        plays = yaml.safe_load(f) or []
    out = {}
    cond = re.compile(r'inventory_hostname\s*==\s*"([^"]+)"')
    for play in plays:
        for task in (play.get("tasks") or []):
            facts = task.get("set_fact") or {}
            if "private_ip" not in facts:
                continue
            m = cond.search(str(task.get("when", "")))
            if m:
                out[m.group(1)] = {
                    "private_ip": facts.get("private_ip", ""),
                    "private_network": facts.get("private_network", ""),
                }
    return out, p


def convert(repo, env):
    cfg, cfg_path = load_config(repo, env)
    tags = cfg.get("tags") or {}
    ips, play_path = private_ips(repo)
    cluster = cfg.get("cluster", env)

    nodes, problems = [], []
    for hostname in sorted(tags):
        m = HOSTNAME_ID.match(hostname)
        if not m:
            # Refused, not skipped. A v1 name that does not carry its server id
            # cannot be adopted, and dropping it silently is how an import turns
            # into "order a replacement".
            problems.append((hostname, "no <env>-<serverid>-<role> in the name"))
            continue
        zones = [z for z in (tags[hostname] or []) if z != "platform"]
        if not zones:
            problems.append((hostname, "no zones in the tags table"))
            continue
        nodes.append({
            "hostname": hostname,
            "zones": zones,
            "machine": cluster,
            "network": {
                "public_ip": "",                      # provider only
                "private_ip": ips.get(hostname, {}).get("private_ip", ""),
                "public_mac": "",                     # provider only
                "private_mac": "",                    # provider only
            },
            "disks": [],                              # provider only
            "provider_metadata": {
                "server_id": m.group("sid"),
                "provider": "scaleway_dedibox",
            },
            "_v1": {"role_in_name": m.group("role"), "env_in_name": m.group("env")},
        })
    return cluster, nodes, problems, cfg_path, play_path


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    repo, env = sys.argv[1], sys.argv[2]
    cluster, nodes, problems, cfg_path, play_path = convert(repo, env)

    print("cluster            %s" % cluster)
    print("configuration      %s" % os.path.relpath(cfg_path, repo))
    print("private ips from   %s" % os.path.relpath(play_path, repo))
    print("nodes              %d" % len(nodes))
    print()
    print("  %-34s %-9s %-15s %s" % ("HOSTNAME", "SERVER_ID", "PRIVATE_IP", "ZONES"))
    for n in nodes:
        z = n["zones"]
        print("  %-34s %-9s %-15s %s" % (
            n["hostname"], n["provider_metadata"]["server_id"],
            n["network"]["private_ip"] or "-",
            z[0] + (" (+%d)" % (len(z) - 1) if len(z) > 1 else "")))
        # The role in the name is not the zones, and saying so is the point.
        role = n["_v1"]["role_in_name"]
        if not any(role in zone for zone in z):
            print("  %-34s %s" % ("", "note: name says '%s', zones say otherwise" % role))

    if problems:
        print("\nREFUSED (%d) - these cannot be adopted as they stand:" % len(problems))
        for h, why in problems:
            print("  %-34s %s" % (h, why))

    missing = [n["hostname"] for n in nodes if not n["network"]["private_ip"]]
    if missing:
        print("\nno private_ip in platform/platform.yaml (%d):" % len(missing))
        for h in missing:
            print("  " + h)
    # A host the playbook gives an IP to but the tags table does not list is the
    # same silent drop in the other direction: it exists in v1 and would simply
    # not be adopted. ski-prod has one.
    _, nodes2, _, _, _ = convert(repo, env)
    known = {n["hostname"] for n in nodes2}
    ips, _ = private_ips(repo)
    orphans = [h for h in sorted(ips) if h not in known and h.startswith(cluster + "-")]
    if orphans:
        print("\nHAS A PRIVATE IP BUT NO ZONES in the tags table (%d):" % len(orphans))
        for h in orphans:
            print("  %-34s %s" % (h, ips[h]["private_ip"]))
        print("  decommissioned, or a gap in the hand-written table - either way,")
        print("  it is not adoptable until someone says which.")

    print("\nalways empty here, needs the provider: public_ip, disks, public_mac, private_mac")

    if "--write" in sys.argv:
        out = sys.argv[sys.argv.index("--write") + 1]
        os.makedirs(out, exist_ok=True)
        for n in nodes:
            n = dict(n)
            n.pop("_v1")
            with io.open(os.path.join(out, n["hostname"] + ".yaml"), "w",
                         encoding="utf-8") as f:
                yaml.safe_dump(n, f, default_flow_style=False, sort_keys=False)
        print("\nwrote %d node files to %s" % (len(nodes), out))


if __name__ == "__main__":
    main()
