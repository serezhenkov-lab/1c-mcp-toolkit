"""Synthetic archive fixtures. They are never executed."""
import hashlib
import json
from pathlib import Path
import struct
import sys
import tempfile
import unittest
from unittest.mock import patch
from zipfile import ZipFile

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import package as kit


def pe(suffix=b""):
    return b"MZ" + bytes(58) + struct.pack("<I", 64) + b"PE\0\0\x64\x86" + suffix


class PackageTests(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        root = Path(work.name)
        for path in ("LICENSE", "1c/MCPToolkit/licenses/Answer42-MIT.txt",
                     "go-proxy/RDP_AGENT.md", "go-proxy/RDP_MONITOR.md"):
            (root/path).parent.mkdir(exist_ok=True, parents=True)
            (root/path).write_bytes(b"fixture")
        fake_root = patch.object(kit, "ROOT", root)
        fake_root.start()
        self.addCleanup(fake_root.stop)
        self.pair = root/"pair"
        self.pair.mkdir()
        self.epf = root/"MCPToolkit__26_D26_P06.epf"
        self.epf.write_bytes(b"fixture")
        self.dump = root/"dump"
        module = self.dump/"MCPToolkit/Ext/ObjectModule.bsl"
        module.parent.mkdir(parents=True)
        module.write_text('Сведения.Вставить("Версия", "26.D26.P06")', encoding="utf-8-sig")
        dll = self.dump/"MCPToolkit/Templates/MCPHttpTransport/Ext/Template.bin"
        dll.parent.mkdir(parents=True)
        dll.write_bytes(pe())
        self.proxy = self.pair/"toolkit-proxy.exe"
        self.plugin = self.pair/"MCPRdpPlugin.dll"
        self.agent = self.pair/"toolkit-agent.exe"
        self.proxy.write_bytes(pe(b"path\ttoolkit-proxy\n1c-toolkit/agent-1 MCPI\2\0\0\0"))
        self.agent.write_bytes(pe(b"path\ttoolkit-proxy/cmd/toolkit-agent\n1c-toolkit/agent-1"))
        self.plugin.write_bytes(pe(kit.digest(self.proxy.read_bytes()).upper().encode()
            + b"MCPDVC1 BCryptGenRandom\0" + "1c-mcp-toolkit-dvc1-".encode("utf-16le")))
        (self.pair/".v8-project.json").write_bytes(b"must-not-be-packaged")
        self.out = root/"out"

    def build(self, agent=None):
        return kit.package(self.pair, self.epf, self.dump, self.out, agent)

    def test_explicit_agent_only(self):
        legacy = self.build()
        extended = self.build(self.agent)
        self.assertNotEqual(legacy, extended)
        for path, enabled in ((legacy, False), (extended, True)):
            self.assertEqual(path.with_suffix(".zip.sha256").read_text().split()[0],
                             hashlib.sha256(path.read_bytes()).hexdigest())
            with ZipFile(path) as archive:
                manifest = json.loads(archive.read("manifest.json"))
                self.assertEqual("Agent/toolkit-agent.exe" in archive.namelist(), enabled)
                self.assertEqual("Agent/Setup.ps1" in archive.namelist(), enabled)
                self.assertEqual("RDP_AGENT.md" in archive.namelist(), enabled)
                self.assertEqual("RDP_MONITOR.md" in archive.namelist(), enabled)
                self.assertEqual(len(manifest["sha256"]), 4 if enabled else 3)
                for name, digest in manifest["sha256"].items():
                    self.assertEqual(hashlib.sha256(archive.read(name)).hexdigest(), digest)
                for name in archive.namelist():
                    self.assertNotIn(".v8-project.json", name)
                    self.assertNotIn(b"must-not-be-packaged", archive.read(name))
                    if name.endswith(".ps1"):
                        self.assertNotIn(b"@@", archive.read(name))
        self.agent.write_bytes(self.agent.read_bytes()+b"other-build")
        self.assertNotEqual(self.build(self.agent), extended)

    def test_mixed_kit(self):
        for data in (b"bad", self.proxy.read_bytes(), self.agent.read_bytes().replace(b"agent-1", b"agent-0")):
            self.agent.write_bytes(data)
            with self.assertRaises(ValueError):
                self.build(self.agent)
        self.proxy.write_bytes(self.proxy.read_bytes()+b"other-build")
        with self.assertRaisesRegex(ValueError, "Plugin was not built"):
            self.build()

    def test_test_plugin_not_packaged(self):
        self.plugin.write_bytes(self.plugin.read_bytes()+"-stand".encode("utf-16le"))
        with self.assertRaisesRegex(ValueError, "release plugin"):
            self.build(self.agent)

    def test_dev_is_separate_and_cannot_mix(self):
        native = self.dump/"MCPToolkit/Templates/MCPHttpTransport/Ext/Template.bin"
        files = (self.proxy, self.plugin, self.agent, native)
        original = [f.read_bytes() for f in files]
        self.proxy.write_bytes(original[0] + b"MCPDEV1 1c-mcp-toolkit-dev1-")
        self.agent.write_bytes(original[2] + b"MCPDEV1 1C-MCP-Toolkit-RDP-Agent-Dev")
        self.plugin.write_bytes(pe(kit.digest(self.proxy.read_bytes()).upper().encode()
            + b"MCPDEV1 BCryptGenRandom\0" + "1c-mcp-toolkit-dev1-".encode("utf-16le")))
        native.write_bytes(pe(b"MCPDEV1" + "MCPToolkit-DEV1".encode("utf-16le")))
        def dev():
            return kit.package(self.pair, self.epf, self.dump, self.out, self.agent, dev=True)
        with ZipFile(dev()) as archive:
            self.assertEqual(json.loads(archive.read("manifest.json"))["rdp_environment"], "dev")
            self.assertEqual(json.loads(archive.read("PC/config.example.json"))["port"], 49371)
            self.assertNotIn("PC/config.channels.example.json", archive.namelist())
            self.assertIn(b"$dev='dev'", archive.read("PC/Setup.ps1"))
        with self.assertRaises(ValueError):
            self.build(self.agent)
        for path, old in zip(files, original):
            data = path.read_bytes()
            path.write_bytes(old)
            with self.assertRaises(ValueError):
                dev()
            path.write_bytes(data)


if __name__ == "__main__":
    unittest.main()
