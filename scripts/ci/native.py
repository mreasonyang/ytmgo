"""Run ytmGO's native CI checks in a fresh Pikroo workspace."""
import argparse
import os
from pathlib import Path
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]


def run(*args, display=False):
    command = list(map(str, args))
    if display and sys.platform == "linux":
        command = ["xvfb-run", "-a", "dbus-run-session", "--", *command]
    print(subprocess.list2cmdline(command), flush=True)
    subprocess.run(command, cwd=ROOT, check=True)


def tests(folder):
    run(sys.executable, "-m", "unittest", "discover", "-s", "scripts/" + folder, "-p", "test_*.py")


def playback(count):
    if sys.platform == "win32":
        os.environ.update(MSYSTEM="UCRT64", MSYS2_PATH_TYPE="inherit")
    run(sys.executable, "scripts/runtime/prepare.py")
    run(sys.executable, "scripts/runtime/prepare.py", "--verify")
    tests("runtime")
    tests("licensing")
    run("go", "build", "-o", "build/native-playback-app-check", ".")
    if not os.environ.get("YTMGO_FIXTURE_FFMPEG"):
        run(sys.executable, "scripts/runtime/prepare_test_ffmpeg.py")
    run(sys.executable, "scripts/runtime/run_tests.py", "--player", "--count", count, display=True)


def login():
    manifest = "native/account-login/Cargo.toml"
    target = ROOT / "build/login-target"
    os.environ["CARGO_TARGET_DIR"] = str(target)
    run("cargo", "test", "--locked", "--manifest-path", manifest)
    tests("login")
    run(sys.executable, "scripts/login/prepare.py")
    run(sys.executable, "scripts/login/prepare.py", "--verify")
    # Still exercise the fixture if the Go suite fails, as in the hosted job.
    try:
        run("go", "test", "./...", display=True)
    finally:
        run("go", "build", "-o", "build/native-app-check", ".")
        run("cargo", "build", "--locked", "--manifest-path", manifest, "--features", "fixture")
        windows = sys.platform == "win32"
        helper = target / "debug" / ("ytmgo-account-login.exe" if windows else "ytmgo-account-login")
        run(sys.executable, "scripts/login/test_lifecycle.py", "--helper", helper,
            "--success-runs", "5" if windows else "1", display=True)


def development(arch):
    from platform import machine
    if sys.platform != "darwin" or {"x86_64": "amd64", "arm64": "arm64"}.get(machine()) != arch:
        raise ValueError("Development packages require a native macOS runner of the selected architecture")
    if not os.environ.get("PIKROO_CI_COMMIT"):
        raise ValueError("Submit development packages with --source commit and a full Git SHA")
    tests("release")
    run("go", "test", "./...")
    tests("licensing")
    tests("login")
    run("go", "vet", "./...")
    run("go", "tool", "mygo", "i18n", "check")
    run("make", "build-app", "BUILD_TYPE=development", "PYTHON=" + sys.executable)
    app = ROOT / ("build/darwin-" + arch) / "ytmGO.app"
    run(sys.executable, "scripts/release/macos_compat.py", "--app", app, "--arch", arch,
        "--receipt", "dist/receipts/dev-" + arch + ".json")
    run(sys.executable, "scripts/release/verify_development.py", "--app", app, "--arch", arch,
        "--out", "dist/unsigned", "--commit", os.environ["PIKROO_CI_COMMIT"], "--branch", "HEAD")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    modes = parser.add_subparsers(dest="mode", required=True)
    modes.add_parser("playback").add_argument("--count", choices=["1", "3", "5"], default="1")
    modes.add_parser("login")
    modes.add_parser("development").add_argument("arch", choices=["arm64", "amd64"])
    args = parser.parse_args()
    os.environ.update(CGO_ENABLED="0", CARGO_BUILD_JOBS="2")
    if sys.platform == "darwin":
        os.environ["MACOSX_DEPLOYMENT_TARGET"] = "13.0"
    if args.mode == "playback":
        playback(args.count)
    elif args.mode == "login":
        login()
    else:
        development(args.arch)
