import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location(
    "dependency_network", Path(__file__).with_name("dependency-network.py")
)
network = importlib.util.module_from_spec(spec)
spec.loader.exec_module(network)


class DependencyNetworkTests(unittest.TestCase):
    def test_private_nonoverlapping_network_is_accepted(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "network.env"
            path.write_text(
                "MACRO_TERMINAL_DEPENDENCY_BIND_ADDRESS=10.0.1.1\n"
                "MACRO_TERMINAL_DEPENDENCY_DOCKER_SUBNET=10.0.1.0/24\n"
                "MACRO_TERMINAL_DEPENDENCY_DOCKER_BRIDGE=br-d57f1d6d9306\n"
                "MACRO_TERMINAL_DEPENDENCY_POD_CIDR=10.42.0.0/16\n"
            )
            self.assertEqual(network.configuration(path), (
                "10.0.1.1", "10.0.1.0/24", "br-d57f1d6d9306", "10.42.0.0/16"
            ))
            original = path.read_text()
            for candidate in (
                original.replace("10.0.1.1", "0.0.0.0"),
                original.replace("10.0.1.1", "8.8.8.8"),
                original.replace("10.0.1.1", "10.0.2.1"),
                original.replace("10.42.0.0/16", "10.0.0.0/16"),
                original.replace("br-d57f1d6d9306", "eth0"),
                original + "UNEXPECTED_SETTING=value\n",
                original + "MACRO_TERMINAL_DEPENDENCY_BIND_ADDRESS=10.0.1.1\n",
            ):
                with self.subTest(candidate=candidate):
                    path.write_text(candidate)
                    with self.assertRaises(ValueError):
                        network.configuration(path)

    def test_port_upgrade_removes_only_obsolete_managed_jumps(self):
        old = "-A PREROUTING -d 10.0.1.0/24 -p tcp -m multiport --dports 1369,5432,6379 -j MT-DEPENDENCIES"
        current = old.replace("1369,5432,6379", network.PORTS)
        unrelated = old.replace("MT-DEPENDENCIES", "OTHER-CHAIN")
        self.assertEqual(network.obsolete_jumps("\n".join((old, current, unrelated))), [old.split()])


if __name__ == "__main__":
    unittest.main()
