"""Installed runner tools for signing and accepting Pikroo development packages."""
import argparse
import json
import os
from pathlib import Path
import platform
import re
import sys
import tempfile

# Install with the adjacent release modules in a trusted checkout. With python -I
# the submitted workspace never participates in Python module resolution.
sys.path.insert(0, str(Path(__file__).resolve().parent))
import macos
import macos_compat
import sign_development
import verify_development as dev


def sign(arch, commit, version, team, keychain):
    incoming = Path("incoming/dist/unsigned").resolve()
    built_arch, archive = sign_development.validate_input(incoming, commit, "HEAD", version)
    if built_arch != arch:
        raise macos.PackageError("Signing input has the wrong architecture")
    identity = macos.signing_identity(keychain, team)
    with tempfile.TemporaryDirectory() as folder:
        macos.run(["ditto", "-x", "-k", archive, folder], "Development app extraction")
        app = Path(folder) / "ytmGO.app"
        macos.sign_app(app, identity, keychain)
        dev.verify_signature(app, team)
        out = Path("dist/signed").resolve()
        out.mkdir(parents=True, exist_ok=False)
        macos.run(["ditto", "-c", "-k", "--keepParent", app, out / "signed-app.zip"],
                  "Signed development archive creation")


def accept(arch, commit, config, team):
    if {"x86_64": "amd64", "arm64": "arm64"}.get(platform.machine()) != arch:
        raise dev.DevelopmentError("Acceptance requires the selected native architecture")
    archive = Path("incoming/dist/signed/signed-app.zip").resolve()
    with tempfile.TemporaryDirectory() as folder:
        macos.run(["ditto", "-x", "-k", archive, folder], "Signed development app extraction")
        app = Path(folder) / "ytmGO.app"
        info = dev.identity(app, config, commit, "HEAD", team)
        macos_compat.inspect(app, arch, config["macos"]["minimumSystemVersion"], config)
        macos_compat.check_helpers(app)
        dev.package(app, arch, Path("dist/development"), info, team)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    signing = commands.add_parser("sign")
    signing.add_argument("--keychain", type=Path, required=True)
    for command in (signing, commands.add_parser("accept")):
        command.add_argument("--team-id", required=True)
        command.add_argument("arch", choices=["arm64", "amd64"])
    args = parser.parse_args()
    commit = os.environ.get("PIKROO_CI_COMMIT", "")
    config = json.loads(Path("mygo.json").read_text())
    if (not re.fullmatch(r"[0-9a-f]{40}", commit) or not os.environ.get("PIKROO_CI_RUN_ID")
            or not re.fullmatch(r"[A-Z0-9]{10}", args.team_id) or config.get("updates") is not None
            or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", config["version"])):
        raise dev.DevelopmentError("Invalid development source, team or update configuration")
    if args.mode == "sign":
        if not args.keychain.is_absolute():
            raise dev.DevelopmentError("Use the absolute path to the signing keychain")
        sign(args.arch, commit, config["version"], args.team_id, args.keychain)
    else:
        accept(args.arch, commit, config, args.team_id)


if __name__ == "__main__":
    main()
