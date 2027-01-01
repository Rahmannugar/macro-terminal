#!/usr/bin/env python3
"""Restrict dependency ports to the existing Docker bridge and Kubernetes pods."""

import ipaddress
import json
from pathlib import Path
import re
import shlex
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
CHAIN = "MT-DEPENDENCIES"
PORTS = "1369,1370,1371,4318,5432,6379"
PREFIX = "MACRO_TERMINAL_DEPENDENCY_"


def run(command, *, payload=None):
    return subprocess.run(command, input=payload, text=True, capture_output=True, check=True).stdout


def configuration(path):
    values = {}
    for line in path.read_text().splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        key, value = line.split("=", 1)
        if key in values:
            raise ValueError("Duplicate network setting")
        values[key] = value
    expected = {PREFIX + suffix for suffix in ("BIND_ADDRESS", "DOCKER_SUBNET", "DOCKER_BRIDGE", "POD_CIDR")}
    if values.keys() != expected:
        raise ValueError("Unexpected or missing network setting")
    address = ipaddress.IPv4Address(values[PREFIX + "BIND_ADDRESS"])
    subnet = ipaddress.IPv4Network(values[PREFIX + "DOCKER_SUBNET"])
    pods = ipaddress.IPv4Network(values[PREFIX + "POD_CIDR"])
    bridge = values[PREFIX + "DOCKER_BRIDGE"]
    if not address.is_private or address.is_loopback or address.is_unspecified:
        raise ValueError("A private bridge address is required")
    if address not in subnet or address in (subnet.network_address, subnet.broadcast_address):
        raise ValueError("Bridge address is outside usable Docker subnet")
    if not subnet.is_private or not pods.is_private or subnet.overlaps(pods):
        raise ValueError("Docker and pod networks must be separate private networks")
    if not re.fullmatch(r"br-[0-9a-f]{12}", bridge):
        raise ValueError("Unexpected production bridge interface")
    return str(address), str(subnet), bridge, str(pods)


def rules(subnet, bridge, pods):
    jump = ["-d", subnet, "-p", "tcp", "-m", "multiport", "--dports", PORTS, "-j", CHAIN]
    allowed = [
        ["-i", "lo", "-j", "RETURN"],
        ["-s", subnet, "-i", bridge, "-j", "RETURN"],
        ["-s", pods, "-i", "cni0", "-j", "RETURN"],
        ["-j", "DROP"],
    ]
    return jump, allowed


def obsolete_jumps(output):
    obsolete = []
    for line in output.splitlines():
        tokens = shlex.split(line)
        if tokens[:1] != ["-A"] or "-j" not in tokens:
            continue
        if tokens[tokens.index("-j") + 1] != CHAIN:
            continue
        if "--dports" not in tokens or tokens[tokens.index("--dports") + 1] != PORTS:
            obsolete.append(tokens)
    return obsolete


def main():
    address, subnet, bridge, pods = configuration(ROOT / "deploy/kubernetes/dependencies.env")
    jump, allowed = rules(subnet, bridge, pods)
    jumps = {
        "raw": ("PREROUTING", jump),
        "filter": ("INPUT", ["-d", address, "-p", "tcp", "-m", "multiport", "--dports", PORTS, "-j", CHAIN]),
    }
    if sys.argv[1:] == ["install-firewall"]:
        for table, (parent, match) in jumps.items():
            # Preserve other chains and validate access again after Service translation.
            lines = [f"*{table}", f":{CHAIN} - [0:0]", f"-F {CHAIN}"]
            lines += [f"-A {CHAIN} " + " ".join(rule) for rule in allowed]
            run(["iptables-restore", "--wait", "5", "--noflush"], payload="\n".join(lines + ["COMMIT", ""]))
            exists = subprocess.run(["iptables", "-w", "5", "-t", table, "-C", parent, *match], capture_output=True)
            if exists.returncode:
                run(["iptables", "-w", "5", "-t", table, "-I", parent, "1", *match])
            # Keep the new guard in place before removing its older port selection.
            current = run(["iptables", "-w", "5", "-t", table, "-S", parent])
            for tokens in obsolete_jumps(current):
                run(["iptables", "-w", "5", "-t", table, "-D", *tokens[1:]])
        print("Private dependency source restrictions installed.")
        return
    if sys.argv[1:] != ["check"]:
        raise ValueError("Use install-firewall or check")
    network = json.loads(run(["docker", "network", "inspect", "macro-terminal-prod_default"]))[0]
    expected = {"Subnet": subnet, "Gateway": address}
    if network["IPAM"]["Config"] != [expected] or bridge != "br-" + network["Id"][:12]:
        raise ValueError("Production bridge changed; review private bindings before deployment")
    interfaces = json.loads(run(["ip", "-j", "-4", "address", "show", "dev", bridge]))
    if not any(item.get("local") == address for interface in interfaces for item in interface["addr_info"]):
        raise ValueError("Private bind address is absent from the Docker bridge")
    for table, (parent, match) in jumps.items():
        run(["iptables", "-w", "5", "-t", table, "-C", parent, *match])
        if obsolete_jumps(run(["iptables", "-w", "5", "-t", table, "-S", parent])):
            raise ValueError("Obsolete dependency firewall port selection remains")
        for rule in allowed:
            run(["iptables", "-w", "5", "-t", table, "-C", CHAIN, *rule])
        actual = run(["iptables", "-w", "5", "-t", table, "-S", CHAIN]).splitlines()
        if actual != [f"-N {CHAIN}"] + [f"-A {CHAIN} " + " ".join(rule) for rule in allowed]:
            raise ValueError("Dependency firewall differs from expected restrictions")
    print("Private bridge and dependency firewall verified.")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError):
        print("Dependency network validation failed; no deployment should proceed.", file=sys.stderr)
        sys.exit(1)
