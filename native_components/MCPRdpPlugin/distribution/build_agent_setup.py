"""Package one verified Windows agent as a per-user WinForms installer."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
from zipfile import ZipFile

from package import HERE, STANDARD, check_agent_kit, check_standard_bundle, digest

BUNDLED_EPF = "Toolkit-" + STANDARD["epf_version"].rsplit(".", 1)[-1] + ".epf"


def collect(archive: Path, expected: str):
    with archive.open("rb") as src:
        if hashlib.file_digest(src, "sha256").hexdigest() != expected.lower():
            raise ValueError("ZIP does not match the independently supplied SHA-256")
        with ZipFile(src) as kit:
            names = kit.namelist()
            if len(names) != len(set(s.casefold() for s in names)):
                raise ValueError("Duplicate ZIP entry")
            manifest = kit.read("manifest.json")
            doc = json.loads(manifest)
            if (doc["format"] != 1 or doc["platform"] != "windows-amd64"
                    or doc["rdp_environment"] not in ("dev", "standard")
                    or doc["agent_protocol"] != "1c-toolkit/agent-1"
                    or not re.fullmatch(r"[0-9]{2}\.[A-Z][0-9]{2}\.[A-Z][0-9]{2}", doc["epf_version"])):
                raise ValueError("Unsupported kit")
            epf = "Terminal/MCPToolkit__" + doc["epf_version"].replace(".", "_") + ".epf"
            payload = ("PC/toolkit-proxy.exe", "PC/MCPRdpPlugin.dll", epf, "Agent/toolkit-agent.exe")
            if set(doc["sha256"]) != set(payload):
                raise ValueError("Unexpected manifest")
            binaries = [kit.read(k) for k in payload]
            if any(digest(data) != doc["sha256"][k] for k, data in zip(payload, binaries)):
                raise ValueError("Payload checksum mismatch")
            proxy, dll, _, agent = binaries
            dev = doc["rdp_environment"] == "dev"
            check_agent_kit(proxy, dll, agent, dev)
            if (digest(proxy).upper().encode() not in dll or (b"MCPDEV1" in agent) != dev
                    or (b"MCPDVC1" in agent) == dev):
                raise ValueError("Wrong environment or plugin")
            release = doc["epf_version"] + "-" + digest(b"".join(binaries))[:16]
            if release != doc["release"]:
                raise ValueError("Release mismatch")
            if not dev and b"rdp-pair-v1" in agent:
                check_standard_bundle(doc["epf_version"], agent, binaries[2], doc["embedded_transport_sha256"])
            setup = kit.read("Agent/Setup.ps1")
            script = setup.decode("utf-8-sig").replace("\r\n", "\n")
            template = (HERE / "Setup.ps1").read_text(encoding="utf-8")
            values = {"SIDE": "Agent", "RELEASE": release, "ENVIRONMENT": doc["rdp_environment"],
                      "AGENT": digest(agent), "MANIFEST": digest(manifest),
                      "HASHES": "@{'toolkit-agent.exe'='" + digest(agent) + "'}"}
            for key, value in values.items():
                template = template.replace("@@" + key + "@@", value)
            if script != template:
                raise ValueError("Agent setup is not the reviewed template")
            return release, dev, agent, setup, binaries[2]


def build(archive, expected, out):
    return compile_installer(*collect(archive, expected), out)


def compile_installer(release, dev, agent, setup, epf, out):
    pairing = b"rdp-pair-v1" in agent
    upgrade = pairing and not dev and b"rdp-upgrade-v1" in agent
    include_epf = pairing and not dev
    if include_epf and (not release.startswith(STANDARD["epf_version"] + "-") or digest(epf) != STANDARD["epf_sha256"]):
        raise ValueError("Expected the pinned Standard EPF")
    out.mkdir(parents=True, exist_ok=True)
    name = "Toolkit-Agent-" + ("Dev-" if dev else "") + release + "-Setup.exe"
    target = out / name
    if target.exists() or target.with_suffix(".exe.sha256").exists():
        raise FileExistsError("Use an empty output directory")
    csc = Path(os.environ["SystemRoot"]) / "Microsoft.NET/Framework64/v4.0.30319/csc.exe"
    with tempfile.TemporaryDirectory(dir=out) as work:
        folder = Path(work)
        service = (HERE / "Service-Agent.ps1").read_text(encoding="utf-8-sig")
        values = {"AGENT": digest(agent), "RELEASE": release, "SUFFIX": "-Dev" if dev else "",
                  "PAIR": "yes" if pairing else "no", "UPGRADE": "yes" if upgrade else "no", "SETUP": digest(setup),
                  "EPF": STANDARD["epf_sha256"] if include_epf else "",
                  "EPF_NAME": BUNDLED_EPF if include_epf else ""}
        for k, v in values.items():
            service = service.replace("@@" + k + "@@", v)
        files = {"toolkit-agent.exe": agent, "Setup.ps1": setup,
                 "Service-Agent.ps1": service.encode("utf-8-sig")}
        if include_epf:
            files[BUNDLED_EPF] = epf
        values["SERVICE"] = digest(files["Service-Agent.ps1"])
        source = (HERE / "AgentSetup.cs").read_text(encoding="utf-8")
        for k, v in values.items():
            source = source.replace("@@" + k + "@@", v)
        (folder / "AgentSetup.cs").write_text(source, encoding="utf-8-sig")
        for k, data in files.items():
            (folder / k).write_bytes(data)
        subprocess.run([csc, "/nologo", "/target:winexe", "/platform:x64", "/optimize+",
                        "/reference:System.Runtime.Serialization.dll",
                        "/out:" + name, *["/resource:" + k + "," + k for k in files],
                        "AgentSetup.cs"], cwd=folder, check=True)
        # rename never replaces a previous product on Windows.
        (folder / name).rename(target)
    sha = digest(target.read_bytes())
    target.with_suffix(".exe.sha256").write_text(f"{sha}  {name}\n", encoding="ascii")
    return target


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("--sha256", required=True, help="Trusted ZIP SHA-256 from the release owner")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    print(build(args.archive, args.sha256, args.out))
