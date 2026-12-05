#!/usr/bin/env python3
"""Build allowlisted webcode archives. Build-host helper only; no Python needed on nodes."""
from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
TARGETS = ("linux/amd64", "linux/arm64", "darwin/arm64", "darwin/amd64", "windows/amd64")


def command(args: list[str], *, env: dict[str, str] | None = None, timeout: int = 240) -> bytes:
    result = subprocess.run(args, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, timeout=timeout, check=False)
    if result.returncode:
        raise RuntimeError(f"command failed ({result.returncode}): {args[0]}\n"
                           + result.stderr.decode("utf-8", errors="replace")[-4000:])
    return result.stdout


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def source_state() -> tuple[str, bool, str]:
    revision = command(["git", "rev-parse", "HEAD"]).decode().strip()
    dirty = bool(command(["git", "status", "--porcelain", "--untracked-files=normal"]).strip())
    names = command(["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"]).split(b"\0")
    digest = hashlib.sha256()
    for raw in sorted(set(names) - {b""}):
        name = raw.decode("utf-8")
        path = ROOT / name
        digest.update(raw + b"\0")
        if path.is_symlink():
            digest.update(b"symlink\0" + os.readlink(path).encode())
        elif path.is_file():
            digest.update(path.read_bytes())
        else:
            digest.update(b"deleted\0")
        digest.update(b"\0")
    return revision, dirty, digest.hexdigest()


def native_report(executable: Path, work: Path, target: str) -> dict:
    raw = command([str(executable), "selftest", "--out", str(work)], timeout=180)
    report = json.loads(raw)
    os_name, arch = target.split("/")
    if (report.get("status") != "passed" or report.get("os") != os_name
            or report.get("arch") != arch
            or report.get("executable_sha256") != sha(executable.read_bytes())
            or len(report.get("steps", [])) != 15
            or not all(step.get("passed") is True for step in report["steps"])):
        raise RuntimeError("native selftest did not return matching complete evidence")
    return report


def archive(destination: Path, name: str, binary: bytes, quickstart: bytes,
            manifest: dict, report: dict | None) -> str:
    # Intentional allowlist. Never walk a project, .webcode, test-state or PKI tree.
    is_windows = manifest["target"].startswith("windows/")
    executable_name = "webcode.exe" if is_windows else "webcode"
    files = {executable_name: binary, "QUICKSTART.md": quickstart,
             "manifest.json": (json.dumps(manifest, indent=2, ensure_ascii=False) + "\n").encode()}
    if report is not None:
        files["native-report.json"] = (json.dumps(report, indent=2, ensure_ascii=False) + "\n").encode()
    if destination.exists():
        raise FileExistsError(f"refusing to overwrite {destination}")
    if is_windows:
        with zipfile.ZipFile(destination, "x", compression=zipfile.ZIP_DEFLATED) as output:
            for file, content in files.items():
                entry = zipfile.ZipInfo(f"{name}/{file}", date_time=(2020, 1, 1, 0, 0, 0))
                entry.create_system = 3
                entry.external_attr = ((0o755 if file == executable_name else 0o644) | 0o100000) << 16
                entry.compress_type = zipfile.ZIP_DEFLATED
                output.writestr(entry, content)
    else:
        with destination.open("xb") as stream, tarfile.open(fileobj=stream, mode="w:gz") as output:
            for file, content in files.items():
                entry = tarfile.TarInfo(f"{name}/{file}")
                entry.size = len(content)
                entry.mode = 0o755 if file == executable_name else 0o644
                entry.mtime = 0
                output.addfile(entry, io.BytesIO(content))
    return sha(destination.read_bytes())


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True, help="new absolute archive directory")
    parser.add_argument("--targets", nargs="+", choices=TARGETS, default=list(TARGETS))
    parser.add_argument("--allow-dirty", action="store_true", help="development build; provenance explicitly says dirty")
    parser.add_argument("--verify-native", action="store_true", help="run selftest for the build host target")
    args = parser.parse_args()
    if not args.out.is_absolute() or args.out.exists():
        parser.error("--out must be a NEW absolute directory")
    if len(set(args.targets)) != len(args.targets):
        parser.error("duplicate target")
    version_match = re.search(r'const Version = "([a-zA-Z0-9._-]+)"', (ROOT / "internal/node/types.go").read_text())
    if not version_match:
        raise RuntimeError("unable to identify source version")
    version = version_match.group(1)
    baseline = source_state()
    revision, dirty, source_hash = baseline
    if dirty and not args.allow_dirty:
        parser.error("source is dirty; commit first or explicitly use --allow-dirty for development")
    go_version = command(["go", "version"]).decode().strip()
    host = "/".join(command(["go", "env", "GOHOSTOS", "GOHOSTARCH"]).decode().split())
    if args.verify_native and host not in args.targets:
        parser.error("--verify-native requires the build host's target in --targets")
    quickstart = (ROOT / "docs/node-quickstart.md").read_bytes()
    args.out.mkdir(mode=0o700)
    entries = []
    with tempfile.TemporaryDirectory(prefix="webcode-build-") as temp:
        work = Path(temp)
        for target in args.targets:
            os_name, arch = target.split("/")
            executable = work / (f"webcode-{os_name}-{arch}" + (".exe" if os_name == "windows" else ""))
            env = dict(os.environ, GOOS=os_name, GOARCH=arch, CGO_ENABLED="0", GOMAXPROCS="4")
            command(["go", "build", "-trimpath", "-buildvcs=true", "-o", str(executable), "./cmd/webcode"], env=env)
            raw = executable.read_bytes()
            report = native_report(executable, work / "native-selftest", target) if args.verify_native and target == host else None
            manifest = {"version": version, "target": target, "source_revision": revision,
                        "source_dirty": dirty, "source_tree_sha256": source_hash,
                        "go_version": go_version, "binary_sha256": sha(raw),
                        "native_validation": "passed-local-isolated" if report else "not-run",
                        "remote_validation": "not-run", "signed_or_notarized": False}
            name = f"webcode-{version}-{os_name}-{arch}"
            destination = args.out / (name + (".zip" if os_name == "windows" else ".tar.gz"))
            checksum = archive(destination, name, raw, quickstart, manifest, report)
            entries.append({"file": destination.name, "sha256": checksum, **manifest})
            print(f"{target}: built; native={manifest['native_validation']}; remote=not-run", flush=True)
        if source_state() != baseline:
            raise RuntimeError("source changed during build; archives are incomplete and must not be released")
    (args.out / "SHA256SUMS").write_text("".join(f"{e['sha256']}  {e['file']}\n" for e in entries))
    (args.out / "index.json").write_text(json.dumps({"status": "complete", "artifacts": entries}, indent=2) + "\n")
    print(str(args.out), flush=True)


if __name__ == "__main__":
    main()
