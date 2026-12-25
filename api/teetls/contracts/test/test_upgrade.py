import copy
import json
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "script"))
from upgrade import compatible


class UpgradeGuardTest(unittest.TestCase):
    def setUp(self):
        self.old = json.loads(Path("out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json").read_text())
        self.new = json.loads(Path("out/Upgrade.t.sol/RegistryV2.json").read_text())
        self.layout = self.new["storageLayout"]

    def test_append_allowed(self):
        compatible(self.old, self.new)

    def test_role_reorder(self):
        fields = self.layout["storage"]
        fields[0]["label"], fields[1]["label"] = fields[1]["label"], fields[0]["label"]
        self.assertRaisesRegex(ValueError, "layout", compatible, self.old, self.new)

    def test_array_element_change(self):
        vendor = next(t for t in self.layout["types"].values() if "members" in t)
        vendor["members"].append(copy.deepcopy(vendor["members"][0]))
        self.assertRaisesRegex(ValueError, "layout", compatible, self.old, self.new)

    def test_index_change(self):
        typ = next(t for t in self.layout["types"].values() if t["encoding"] == "mapping")
        typ["value"] = "t_bool"
        self.assertRaisesRegex(ValueError, "layout", compatible, self.old, self.new)

    def test_abi_change(self):
        self.new["abi"] = [e for e in self.new["abi"] if e.get("name") != "isAllowedBatch"]
        self.assertRaisesRegex(ValueError, "ABI", compatible, self.old, self.new)

    def test_forbid_second_upgrade_path(self):
        self.new["abi"].append({"name": "upgradeToAndCall", "type": "function"})
        self.assertRaisesRegex(ValueError, "upgrade interface", compatible, self.old, self.new)
