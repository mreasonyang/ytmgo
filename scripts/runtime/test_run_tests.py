import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import zipfile

from prepare_test_ffmpeg import prepare
from run_tests import main, PLAYER_CASES, run_tests


class RuntimeTestDiagnosticsTests(unittest.TestCase):
    def run_fixture(self, component, stdout, stderr="", returncode=1):
        output = io.StringIO()
        result = subprocess.CompletedProcess([], returncode, stdout, stderr)
        with patch("run_tests.subprocess.run", return_value=result), contextlib.redirect_stdout(output):
            passed = run_tests(component, ["synthetic-command"], {})
        return passed, output.getvalue(), json.loads(output.getvalue())

    def test_go_failure_emits_static_name_and_source_without_private_values(self):
        events = [
            {"Action": "output", "Test": "TestNativeProofDOMHasNoPlaybackAPIs",
             "Output": "    native_test.go:65: synthetic-private-diagnostic\n"},
            {"Action": "fail", "Test": "TestNativeProofDOMHasNoPlaybackAPIs/synthetic-private-case"},
        ]
        passed, raw, summary = self.run_fixture("go", "\n".join(map(json.dumps, events)), "synthetic-private-stderr")
        self.assertFalse(passed)
        self.assertEqual(summary["failed_tests"], ["TestNativeProofDOMHasNoPlaybackAPIs"])
        self.assertEqual(summary["test_locations"], ["native_test.go:65"])
        self.assertNotIn("synthetic-private", raw)

    def test_rust_failure_omits_panic_payload_and_stderr(self):
        passed, raw, summary = self.run_fixture("rust", "test tests::bounded_protocol ... FAILED\nsynthetic-private-panic", "synthetic-private-stderr")
        self.assertFalse(passed)
        self.assertEqual(summary["failed_tests"], ["tests::bounded_protocol"])
        self.assertNotIn("synthetic-private", raw)

    def test_only_closed_error_categories_are_reported(self):
        event = {"Action": "output", "Output": "    native_test.go:65: context deadline exceeded\n"}
        _, _, summary = self.run_fixture("go", json.dumps(event))
        self.assertEqual(summary["failure_categories"], ["context deadline exceeded"])

    def test_malformed_output_cannot_enter_summary(self):
        for component, data in [("go", "synthetic-private\n[]\nnull"),
                                ("go", json.dumps({"Action": "fail", "Test": "synthetic-private"})),
                                ("rust", "test invalid name synthetic-private ... FAILED")]:
            with self.subTest(component=component):
                passed, raw, summary = self.run_fixture(component, data)
                self.assertFalse(passed)
                self.assertEqual(summary["failed_tests"], [])
                self.assertNotIn("synthetic-private", raw)

    def test_success_still_requires_successful_exit(self):
        passed, _, summary = self.run_fixture("go", "synthetic-private-output", returncode=0)
        self.assertTrue(passed)
        self.assertEqual(summary["status"], "pass")

    def test_skipped_or_missing_decoder_test_fails_even_on_zero_exit(self):
        events = [{"Action": "pass", "Test": name} for name in PLAYER_CASES[2:]]
        events += [{"Action": "skip", "Test": PLAYER_CASES[0]},
                   {"Action": "pass", "Test": PLAYER_CASES[1] + "/subtest"}]
        passed, _, summary = self.run_fixture("player", "\n".join(map(json.dumps, events)), returncode=0)
        self.assertFalse(passed)
        self.assertEqual(summary["failed_tests"], sorted(PLAYER_CASES[:2]))

    def test_each_decoder_case_must_pass_for_every_repetition(self):
        events = [json.dumps({"Action": "pass", "Test": name}) for name in PLAYER_CASES] * 3
        with contextlib.redirect_stdout(io.StringIO()):
            for lines, ok in [(events, True), (events[:-1], False)]:
                result = subprocess.CompletedProcess([], 0, "\n".join(lines), "")
                with patch("run_tests.subprocess.run", return_value=result):
                    self.assertEqual(run_tests("player", [], {}, count=3), ok)


class OfflineDecoderTests(unittest.TestCase):
    def test_player_requires_both_tools_and_disables_live_flags(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            decoder = root / "build/runtime/ffmpeg.exe"
            decoder.parent.mkdir(parents=True)
            fixture = root / "separate-encoder.exe"
            environment = {"YTMGO_LIVE_PROOF_HOME": "1", "YTMGO_TEST_ANONYMOUS_WARM": "1",
                           "YTMGO_FIXTURE_FFMPEG": str(fixture), "YTMGO_RUNTIME_DIR": "other"}
            with patch("run_tests.ROOT", root), patch("run_tests.sys.platform", "win32"), \
                    patch("run_tests.sys.argv", ["run_tests.py", "--player", "--count", "3"]), \
                    patch.dict(os.environ, environment, clear=True), contextlib.redirect_stdout(io.StringIO()), \
                    patch("run_tests.run_tests", return_value=True) as run:
                self.assertEqual(main(), 1)
                decoder.touch()
                self.assertEqual(main(), 1)
                run.assert_not_called()
                fixture.touch()
                self.assertEqual(main(), 0)
                self.assertEqual([call.args[0] for call in run.call_args_list], ["rust", "go", "player"])
                _, command, env, count = run.call_args.args
                self.assertIn("-count=3", command)
                self.assertEqual(count, 3)
                self.assertEqual(env["YTMGO_RUNTIME_DIR"], str(decoder.parent))
                self.assertEqual(env["YTMGO_FIXTURE_FFMPEG"], str(fixture))
                self.assertNotIn("YTMGO_LIVE_PROOF_HOME", env)
                self.assertNotIn("YTMGO_TEST_ANONYMOUS_WARM", env)

    def test_only_verified_encoder_is_staged_outside_runtime(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            wheel = root / "fixture.whl"
            with zipfile.ZipFile(wheel, "w") as archive:
                archive.writestr("imageio_ffmpeg/binaries/ffmpeg-test", b"binary")
                archive.writestr("imageio_ffmpeg/other.py", b"unused")
            with patch("prepare_test_ffmpeg.sys.platform", "linux"), \
                    patch("prepare_test_ffmpeg.platform.machine", return_value="x86_64"), \
                    patch("prepare_test_ffmpeg.verified", return_value=wheel) as verify:
                output = prepare(root / "test-tools")
            url, _, digest = verify.call_args.args
            self.assertIn("imageio_ffmpeg-0.6.0-py3-none-manylinux2014_x86_64.whl", url)
            self.assertRegex(digest, r"^[0-9a-f]{64}$")
            self.assertEqual(output.read_bytes(), b"binary")
            self.assertEqual(list((root / "test-tools").iterdir()), [output])


if __name__ == "__main__":
    unittest.main()
