"""Build, verify and store a macOS test package on the Pikroo primary."""
import argparse
import json
from pathlib import Path
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
WORKFLOWS = {"dev-macos-arm64": "arm64", "dev-macos-amd64": "amd64"}


def store(cli, run_id):
    run = cli("ci", "wait", run_id)
    arch = WORKFLOWS.get(run["workflow"])
    if not arch or run["project"] != "ytmgo" or run["source"] != "commit" or run["state"] != "succeeded":
        raise ValueError("Expected a successful ytmGO development package run from a commit")
    candidate = cli("pkg", "preflight", "--project", "ytmgo", "--run", run_id, "--release", "test-package")
    release = candidate["release"]
    files = {file["name"] for file in release["files"]}
    archives = {name for name in files if name.endswith("-dev-" + run["commit"][:12] + "-darwin-" + arch + ".zip")}
    if (release["owner"] != "ytmgo" or release["format"] != "generic" or release["name"] != "ytmgo-dev-darwin-" + arch
            or release["version"] != run_id or release["source"]["commit"] != run["commit"]
            or release["source"]["run_id"] != run_id or release["destination"] != "primary"
            or [a["job_id"] for a in release["source"]["attempts"]] != ["accept/darwin/" + arch]
            or len(archives) != 1 or files != archives | {"build.json", "SHA256SUMS"}):
        raise ValueError("Test package coordinates, files or source differ from the requested run")
    return cli("pkg", "promote", "--candidate", candidate["candidate"], "--confirm", candidate["digest"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--arch", choices=["arm64", "amd64", "all"])
    mode.add_argument("--resume", metavar="RUN", help="finish storing an existing run")
    parser.add_argument("--ref", help="Git revision to build (default HEAD)")
    parser.add_argument("--state-dir", type=Path, help="Pikroo primary state directory")
    args = parser.parse_args()
    if args.resume and args.ref:
        parser.error("--ref applies to a new build")
    command = ["pikroo"]
    if args.state_dir:
        command += ["--state-dir", str(args.state_dir.resolve())]

    def cli(*words):
        return json.loads(subprocess.check_output([*command, *words], cwd=ROOT))

    runs = []
    failed = False
    if args.resume:
        runs.append(args.resume)
    else:
        commit = subprocess.check_output(["git", "rev-parse", "--verify", "--end-of-options",
                                          (args.ref or "HEAD") + "^{commit}"], cwd=ROOT, text=True).strip()
        for workflow, arch in WORKFLOWS.items():
            if (args.arch or "arm64") in ("all", arch):
                try:
                    run = cli("ci", "run", workflow, "--project", "ytmgo", "--root", str(ROOT),
                              "--source", "commit", "--ref", commit)
                except subprocess.CalledProcessError:
                    print(f"Could not submit {workflow} for {commit}", file=sys.stderr)
                    failed = True
                    continue
                runs.append(run["run_id"])
                print(f"{arch} {commit}: {run['run_id']}", file=sys.stderr, flush=True)
    for run_id in runs:
        try:
            print(json.dumps(store(cli, run_id), ensure_ascii=False), flush=True)
        except (ValueError, subprocess.CalledProcessError) as exc:
            print(f"{run_id}: {exc}", file=sys.stderr)
            failed = True
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
