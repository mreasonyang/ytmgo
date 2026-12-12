#!/usr/bin/env python3
"""Offline native protocol tests, optionally decoding synthetic local media."""
import argparse
from collections import Counter
import json
import os
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[2]
FAILURE_CATEGORIES = {"context deadline exceeded", "script_process_failed", "script_protocol_failed",
                      "script_result_failed", "script_timeout", "runtime_missing", "cache_limit"}
PLAYER_CASES = (
    "TestActualDecoderStallRemainsCancelable", "TestActualDecoderSurvivesTransientStall",
    "TestEmptySeekPreservesPauseAndReachesNaturalEnd", "TestFFmpegActualSeek",
    "TestFFmpegEndedRestartLocal", "TestFFmpegRetriesSameStreamAndHonorsDeadline",
    "TestFFmpegSeekUsesRecordingTimeline", "TestFFmpegTailSeekUsesRangesAndMatchesPCM",
    "TestFFmpegVideoActualSeek", "TestFFmpegVideoBFrameSeekMatchesLocalReference",
    "TestFFmpegVideoCloseCancelsBridgeRequest", "TestFFmpegVideoHeadersAndRetryBoundaries",
    "TestFFmpegVideoQualityProducesHDFrames",
)


def run_tests(component, command, env, count=1):
    # Dependency/test output can contain private values. Keep it local and emit
    # only static test identifiers and source locations, never raw diagnostics.
    result = subprocess.run(command, cwd=ROOT, env=env, capture_output=True,
                            encoding="utf-8", errors="replace")
    failed, locations, categories = set(), set(), set()
    passed = Counter()
    for line in result.stdout.splitlines():
        if component in ("go", "player"):
            try:
                event = json.loads(line)
            except (ValueError, TypeError):
                continue
            if not isinstance(event, dict):
                continue
            test = str(event.get("Test", ""))
            name = test.split("/", 1)[0]
            if component == "player" and test in PLAYER_CASES and event.get("Action") == "pass":
                passed[test] += 1
            if event.get("Action") == "fail" and re.fullmatch(r"Test[A-Za-z0-9_]{1,120}", name):
                failed.add(name)
            location = re.search(r"\b((?:native|streaming|player|decoder_seek|decoder_recovery|video|"
                                 r"video_quality_decoder|video_seek_regression)_test\.go:\d+):",
                                 str(event.get("Output", "")))
            if location:
                locations.add(location[1])
                message = str(event.get("Output", ""))[location.end():].strip()
                if message in FAILURE_CATEGORIES:
                    categories.add(message)
        else:
            match = re.fullmatch(r"test ([A-Za-z_][A-Za-z0-9_:]{0,160}) \.\.\. FAILED", line)
            if match:
                failed.add(match[1])
    if component == "player":
        # A skip or a renamed test is not successful decoder acceptance.
        failed.update(test for test in PLAYER_CASES if passed[test] != count)
    ok = result.returncode == 0 and not failed
    summary = {"native_runtime_component": component, "status": "pass" if ok else "fail",
               "exit_code": result.returncode, "failed_tests": sorted(failed)}
    if component == "player":
        summary["passed_cases"] = sum(passed.values())
    if not ok:
        summary["test_locations"] = sorted(locations)
        summary["failure_categories"] = sorted(categories)
    print(json.dumps(summary), flush=True)
    return ok


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--count", type=int, choices=(1, 3, 5), default=1)
    parser.add_argument("--player", action="store_true", help="also require the bundled decoder and fixture encoder")
    args = parser.parse_args()
    suffix = ".exe" if sys.platform == "win32" else ""
    runtime = ROOT / "build/runtime"
    env = {key: value for key, value in os.environ.items() if not key.startswith("YTMGO_LIVE_")}
    env["YTMGO_TEST_NATIVE_HOST"] = str(runtime / ("ytmgo-playback-host" + suffix))
    env["YTMGO_TEST_PROOF_DOM"] = "1"
    env.pop("YTMGO_TEST_ANONYMOUS_WARM", None)
    # Match the packaged build profile and reuse its dependencies, rather than
    # rebuilding the entire WebView stack in a second, debug target directory.
    commands = [("rust", ["cargo", "test", "--release", "--locked", "--target-dir", str(ROOT / "build/playback-target"),
                          "--manifest-path", str(ROOT / "native/playback-host/Cargo.toml")]),
                ("go", ["go", "test", "-json", "./internal/streaming", "-count=" + str(args.count)])]
    if args.player:
        fixture = Path(env.get("YTMGO_FIXTURE_FFMPEG") or ROOT / "build/test-tools" / ("fixture-ffmpeg" + suffix)).resolve()
        if not (runtime / ("ffmpeg" + suffix)).is_file() or not fixture.is_file():
            print("Missing decoder or fixture encoder. Run prepare.py and prepare_test_ffmpeg.py first.")
            return 1
        env["YTMGO_RUNTIME_DIR"] = str(runtime)
        env["YTMGO_FIXTURE_FFMPEG"] = str(fixture)
        commands.append(("player", ["go", "test", "-json", "./internal/player", "-run",
                                    "^(" + "|".join(PLAYER_CASES) + ")$", "-count=" + str(args.count), "-timeout=15m"]))
    print(json.dumps({"native_runtime_test_count": args.count}), flush=True)
    for component, command in commands:
        print(json.dumps({"native_runtime_component": component, "status": "running"}), flush=True)
        if not run_tests(component, command, env, args.count):
            print("Native runtime tests failed")
            return 1
    print("Native runtime tests passed (offline, audio disabled)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
