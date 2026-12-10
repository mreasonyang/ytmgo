#!/usr/bin/env python3
"""Package a complete macOS build; never emit raw signing diagnostics."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
SECRET_NAMES = (
    "MACOS_CERTIFICATE_P12_BASE64", "MACOS_CERTIFICATE_PASSWORD",
    "APPLE_ID", "APPLE_APP_SPECIFIC_PASSWORD",
    "MYGO_UPDATER_PRIVATE_KEY",
)
MACH_HEADERS = {bytes.fromhex(value) for value in (
    "feedface", "cefaedfe", "feedfacf", "cffaedfe", "cafebabe", "bebafeca",
    "cafebabf", "bfbafeca",
)}


class PackageError(Exception):
    pass


class DiskImageError(PackageError):
    def __init__(self, stage, category, returncode):
        self.category = category
        super().__init__(stage + " failed (" + category + ", exit " + str(returncode) + ")")


def disk_image_failure_category(output):
    # Only fixed categories cross into annotations; no raw paths or diagnostics.
    output = output.lower()
    for phrase, category in (
        (b"resource busy", "resource_busy"),
        (b"no space left", "insufficient_space"),
        (b"not enough space", "insufficient_space"),
        (b"out of space", "insufficient_space"),
        (b"permission denied", "permission_denied"),
        (b"operation not permitted", "permission_denied"),
        (b"device not configured", "device_unavailable"),
        (b"invalid argument", "invalid_argument"),
    ):
        if phrase in output:
            return category
    return "disk_image_tool_error"


def notary_failure_category(output):
    """Keep only fixed categories; notarytool may echo account identifiers."""
    output = output.lower()
    status = re.search(rb"\b(?:http(?: status)?(?: code)?|status(?: code)?)\s*[:=]?\s*([1-5][0-9]{2})\b", output)
    if status:
        code = int(status[1])
        if code == 401:
            return "authentication_rejected"
        if code == 403:
            return "access_denied"
        if code == 429:
            return "rate_limited"
        if code >= 500:
            return "service_unavailable"
    for phrases, category in (
        ((b"invalid credentials", b"username or password is incorrect", b"authentication failed"), "authentication_rejected"),
        ((b"timed out", b"timeout"), "network_timeout"),
        ((b"could not resolve", b"cannot find host", b"hostname could not be found"), "dns_failed"),
        ((b"ssl", b"tls", b"certificate verification", b"certificate for this server"), "tls_failed"),
        ((b"network connection", b"could not connect", b"connection refused", b"network is unreachable"), "connection_failed"),
        ((b"not a tty", b"inappropriate ioctl", b"unable to read password"), "prompt_input_failed"),
        ((b"keychain",), "keychain_failed"),
    ):
        if any(phrase in output for phrase in phrases):
            return category
    return "notary_tool_error"


def run(args, stage, capture=False, input_bytes=None):
    # Credentials go only to the intended Apple tools. Child build/packaging
    # commands do not inherit the signing secrets, and no command or raw output
    # is logged. CalledProcessError must never escape with its argv attached.
    child_env = {key: value for key, value in os.environ.items() if key not in SECRET_NAMES}
    disk_image_tool = Path(args[0]).name == "hdiutil"
    notary_validation = stage == "Notarization credential validation"
    options = {"timeout": 120} if notary_validation else {}
    try:
        result = subprocess.run(
            [str(arg) for arg in args], cwd=ROOT, env=child_env,
            stdout=subprocess.PIPE if capture or notary_validation else subprocess.DEVNULL,
            stderr=subprocess.PIPE if disk_image_tool or notary_validation else subprocess.DEVNULL,
            check=False, input=input_bytes, **options,
        )
    except subprocess.TimeoutExpired:
        if notary_validation:
            raise PackageError(stage + " failed (validation_timeout)") from None
        raise
    if result.returncode:
        if disk_image_tool:
            raise DiskImageError(stage, disk_image_failure_category(result.stderr), result.returncode)
        if notary_validation:
            output = (result.stderr or b"") + b"\n" + (result.stdout or b"")
            raise PackageError(stage + " failed (" + notary_failure_category(output) +
                               ", exit " + str(result.returncode) + ")")
        raise PackageError(stage + " failed")
    return result.stdout if capture else b""


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            value.update(chunk)
    return value.hexdigest()


def required(name):
    value = os.environ.get(name, "")
    if not value:
        raise PackageError("Missing setting: " + name)
    return value


def write_secret(name, destination):
    try:
        data = base64.b64decode(required(name), validate=True)
    except ValueError:
        raise PackageError("Invalid base64 setting: " + name) from None
    if not data:
        raise PackageError("Empty file setting: " + name)
    with destination.open("xb") as stream:
        destination.chmod(0o600)
        stream.write(data)


def signing_directory():
    return Path(required("RUNNER_TEMP")) / "ytmgo-signing"


def cleanup():
    directory = signing_directory()
    keychain = directory / "signing.keychain-db"
    if keychain.exists():
        run(["security", "delete-keychain", keychain], "Temporary keychain removal")
    if directory.exists():
        shutil.rmtree(directory)


def import_identity(directory):
    directory.mkdir(mode=0o700)
    certificate = directory / "certificate.p12"
    write_secret("MACOS_CERTIFICATE_P12_BASE64", certificate)
    password = required("MACOS_CERTIFICATE_PASSWORD")
    team = required("APPLE_TEAM_ID")
    if not re.fullmatch(r"[A-Z0-9]{10}", team):
        raise PackageError("Invalid APPLE_TEAM_ID")
    keychain = directory / "signing.keychain-db"
    keychain_password = secrets.token_urlsafe(32)
    run(["security", "create-keychain", "-p", keychain_password, keychain], "Keychain creation")
    run(["security", "set-keychain-settings", "-lut", "7200", keychain], "Keychain configuration")
    run(["security", "unlock-keychain", "-p", keychain_password, keychain], "Keychain unlock")
    run(["security", "import", certificate, "-P", password, "-k", keychain,
         "-T", "/usr/bin/codesign"], "Certificate import")
    certificate.unlink()
    run(["security", "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:",
         "-s", "-k", keychain_password, keychain], "Signing key access configuration")
    return signing_identity(keychain, team), keychain


def signing_identity(keychain, team):
    identities = run(["security", "find-identity", "-v", "-p", "codesigning", keychain],
                     "Signing identity lookup", capture=True).decode()
    matches = re.findall(r'\b([A-F0-9]{40}) "Developer ID Application: [^"\n]+ \(' + team + r'\)"', identities)
    if len(matches) != 1:
        raise PackageError("Expected exactly one valid Developer ID Application identity for APPLE_TEAM_ID")
    return matches[0]


def macho_files(app):
    paths = []
    for path in app.rglob("*"):
        if path.is_symlink() or not path.is_file():
            continue
        with path.open("rb") as stream:
            if stream.read(4) in MACH_HEADERS:
                paths.append(path)
    return sorted(paths, key=lambda path: (-len(path.parts), path.as_posix()))


def sign(path, identity, keychain, entitlements=None):
    args = ["codesign", "--force", "--sign", identity, "--keychain", keychain,
            "--timestamp"]
    if path.suffix != ".dmg":
        args += ["--options", "runtime"]
    if entitlements:
        args += ["--entitlements", entitlements]
    run(args + [path], "Code signing")


def refresh_manifests(app):
    resources = app / "Contents/Resources"
    runtime = resources / "runtime"
    manifest_path = runtime / "manifest.json"
    manifest = json.loads(manifest_path.read_text())
    for name in manifest["sha256"]:
        path = runtime / name
        if not path.resolve().is_relative_to(runtime.resolve()) or not path.is_file():
            raise PackageError("Invalid runtime manifest entry")
        manifest["sha256"][name] = digest(path)
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n")
    login = resources / "login"
    manifest_path = login / "manifest.json"
    manifest = json.loads(manifest_path.read_text())
    helper = login / manifest["executable"]
    if not helper.resolve().is_relative_to(login.resolve()) or not helper.is_file():
        raise PackageError("Invalid login manifest entry")
    manifest["sha256"] = digest(helper)
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n")


def sign_app(app, identity, keychain):
    binaries = macho_files(app)
    if not binaries:
        raise PackageError("No Mach-O code in app")
    for path in binaries:
        sign(path, identity, keychain)
    bundles = [path for path in app.rglob("*") if path.is_dir() and not path.is_symlink()
               and path.suffix in {".app", ".framework", ".xpc", ".appex", ".bundle", ".plugin"}
               and any(path in binary.parents for binary in binaries)]
    for path in sorted(bundles, key=lambda path: -len(path.parts)):
        sign(path, identity, keychain)
    refresh_manifests(app)
    sign(app, identity, keychain)
    run(["codesign", "--verify", "--deep", "--strict", app], "App signature verification")
    for path in binaries:
        run(["codesign", "--verify", "--strict", path], "Embedded code signature verification")
    # Both signed helpers execute on their native runners before publication.


def notarize(path, directory):
    keychain = directory / "signing.keychain-db"
    ready = directory / "notary-profile-ready"
    profile = "ytmgo-notary"
    if not ready.exists():
        # notarytool's secure prompt accepts stdin. The password never enters
        # argv or a plaintext file; subsequent submissions use this temporary
        # keychain profile. Credential validation remains enabled.
        run(["xcrun", "notarytool", "store-credentials", profile,
             "--apple-id", required("APPLE_ID"), "--team-id", required("APPLE_TEAM_ID"),
             "--keychain", keychain], "Notarization credential validation",
            input_bytes=(required("APPLE_APP_SPECIFIC_PASSWORD") + "\n").encode())
        ready.touch()
    output = run(["xcrun", "notarytool", "submit", path,
                  "--keychain-profile", profile, "--keychain", keychain,
                  "--wait", "--timeout", "25m", "--output-format", "json"], "Apple notarization", capture=True)
    result = json.loads(output)
    if result.get("status") != "Accepted":
        raise PackageError("Apple notarization was not accepted")
    submission_id = str(uuid.UUID(result["id"]))
    print("Apple notarization accepted; submission " + submission_id, flush=True)


def staple(path):
    run(["xcrun", "stapler", "staple", path], "Ticket stapling")
    run(["xcrun", "stapler", "validate", path], "Stapled ticket verification")


def disk_image_command(args, stage):
    for attempt in range(5):
        try:
            return run(["hdiutil", *args], stage)
        except DiskImageError as error:
            if error.category != "resource_busy" or attempt == 4:
                raise
            time.sleep(2 ** (attempt + 1))


def create_disk_image(app, dmg):
    # Follow MyGo's disk-image path: materialize APFS clones, let HFS+ size
    # blocks/catalogs for many small files, then compress the writable image.
    # The signed/stapled app must remain byte-identical through this process.
    with tempfile.TemporaryDirectory(prefix="ytmgo-dmg-") as temporary:
        work = Path(temporary)
        contents = work / "src"
        contents.mkdir()
        run(["ditto", "--noclone", app, contents / app.name], "Disk image app copy")
        (contents / "Applications").symlink_to("/Applications", target_is_directory=True)
        writable = work / "rw.dmg"
        disk_image_command(["create", "-ov", "-volname", "ytmGO", "-srcfolder", contents,
                            "-fs", "HFS+", "-fsargs", "-c c=64,a=16,e=16", "-format", "UDRW", writable],
                           "Disk image creation")
        disk_image_command(["convert", writable, "-format", "UDZO", "-ov", "-o", dmg], "Disk image compression")


def package(mode, arch="arm64", output=None):
    if arch not in {"arm64", "amd64"}:
        raise PackageError("Unsupported architecture")
    config = json.loads((ROOT / "mygo.json").read_text())
    version = config["version"]
    if not re.fullmatch(r"[0-9A-Za-z.+-]+", version):
        raise PackageError("Invalid app version")
    app = ROOT / ("build/darwin-" + arch) / (config.get("name", "ytmgo") + ".app")
    if not app.is_dir():
        raise PackageError("Build the complete target app first")
    run([sys.executable, ROOT / "scripts/licensing/prepare.py", "--bundle", app / "Contents/Resources"],
        "Packaged licenses and corresponding source verification")
    output = Path(output) if output else ROOT / "dist/macos"
    if output.exists():
        raise PackageError("Output directory already exists; use a clean build workspace")
    output.mkdir(parents=True)
    directory = None
    try:
        if mode != "unsigned":
            directory = signing_directory()
            identity, keychain = import_identity(directory)
            sign_app(app, identity, keychain)
            if mode == "notarized":
                submission = directory / "app.zip"
                run(["ditto", "-c", "-k", "--keepParent", app, submission], "Notarization archive creation")
                notarize(submission, directory)
                staple(app)
                run(["spctl", "--assess", "--type", "execute", app], "App Gatekeeper assessment")
        else:
            run(["codesign", "--verify", "--deep", "--strict", app], "Ad-hoc app signature verification")
        name = "ytmgo-" + version + "-" + arch + "-" + mode
        archive = output / (name + ".zip")
        run(["ditto", "-c", "-k", "--keepParent", app, archive], "App archive creation")
        dmg = output / (name + ".dmg")
        create_disk_image(app, dmg)
        if mode != "unsigned":
            sign(dmg, identity, keychain)
            run(["codesign", "--verify", "--strict", dmg], "Disk image signature verification")
            if mode == "notarized":
                notarize(dmg, directory)
                staple(dmg)
                run(["spctl", "--assess", "--type", "open", "--context", "context:primary-signature", dmg],
                    "Disk image Gatekeeper assessment")
        update_files = []
        if mode == "notarized" and config.get("updates"):
            run([ROOT / "build/release/update-package", "--app", app, "--out", output, "--arch", arch],
                "Signed updater package creation", input_bytes=required("MYGO_UPDATER_PRIVATE_KEY").encode())
            update_files = [output / ("ytmgo-" + version + "-darwin-" + arch + ".tar.gz"),
                            output / ("update-darwin-" + arch + ".json")]
        metadata = {
            "version": version, "architecture": arch, "mode": mode,
            "minimum_macos": config["macos"]["minimumSystemVersion"],
            "commit": os.environ.get("GITHUB_SHA", "local"),
            "run_url": "https://github.com/" + os.environ.get("GITHUB_REPOSITORY", "mreasonyang/ytmgo")
                       + "/actions/runs/" + os.environ.get("GITHUB_RUN_ID", "local"),
            "developer_id_signed": mode != "unsigned", "notarized": mode == "notarized",
            "signed_updates": bool(update_files),
        }
        metadata_path = output / ("build.json" if arch == "arm64" else "build-amd64.json")
        metadata_path.write_text(json.dumps(metadata, indent=2) + "\n")
        (output / "SHA256SUMS").write_text("".join(
            digest(path) + "  " + path.name + "\n" for path in (archive, dmg, metadata_path, *update_files)))
        print("Packaged macOS " + arch + " build: " + mode, flush=True)
    finally:
        if directory is not None:
            cleanup()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    build = commands.add_parser("package")
    build.add_argument("--mode", choices=("unsigned", "developer-id", "notarized"), required=True)
    build.add_argument("--arch", choices=("arm64", "amd64"), default="arm64")
    build.add_argument("--out", type=Path)
    commands.add_parser("cleanup")
    args = parser.parse_args()
    try:
        if args.command == "cleanup":
            cleanup()
        elif sys.platform != "darwin":
            raise PackageError("macOS is required")
        else:
            package(args.mode, args.arch, args.out)
    except Exception as error:
        # Print only our fixed categories, never arbitrary exception messages,
        # commands, environment values, notary responses or tool diagnostics.
        message = str(error) if isinstance(error, PackageError) else "operation failed"
        if os.environ.get("GITHUB_ACTIONS") == "true":
            print("::error title=macOS packaging::" + message)
        print("Packaging: " + message, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
