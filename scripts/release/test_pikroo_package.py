import unittest
from unittest.mock import Mock

from scripts.ci import dev_package


class TestPackagePromotion(unittest.TestCase):
    def setUp(self):
        self.run_id = "test-run"
        commit = "a" * 40
        self.run = {"project": "ytmgo", "workflow": "dev-macos-arm64", "source": "commit",
                    "state": "succeeded", "commit": commit}
        names = ["ytmgo-1.2.3-dev-" + commit[:12] + "-darwin-arm64.zip", "build.json", "SHA256SUMS"]
        self.release = {"owner": "ytmgo", "format": "generic", "name": "ytmgo-dev-darwin-arm64",
                        "version": self.run_id, "destination": "primary",
                        "source": {"run_id": self.run_id, "commit": commit, "attempts": [{"job_id": "accept/darwin/arm64"}]},
                        "files": [{"name": name} for name in names]}
        self.candidate = {"candidate": "candidate-id", "digest": "manifest-digest", "release": self.release}

    def test_confirm_accepted_package_on_the_primary(self):
        cli = Mock(side_effect=[self.run, self.candidate, self.release])
        self.assertEqual(dev_package.store(cli, self.run_id), self.release)
        cli.assert_called_with("pkg", "promote", "--candidate", "candidate-id", "--confirm", "manifest-digest")

    def test_reject_builder_output_or_unexpected_destination(self):
        for field, wrong in (("source", {**self.release["source"], "attempts": [{"job_id": "build/darwin/arm64"}]}),
                             ("destination", "external"), ("version", "another-run"), ("files", [])):
            with self.subTest(field=field):
                candidate = {**self.candidate, "release": {**self.release, field: wrong}}
                cli = Mock(side_effect=[self.run, candidate])
                with self.assertRaises(ValueError):
                    dev_package.store(cli, self.run_id)
                self.assertEqual(cli.call_count, 2)
