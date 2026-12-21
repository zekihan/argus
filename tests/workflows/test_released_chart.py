"""The released-chart check never selects the release it is building."""
import os
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]


def select(tags, ref="", unpublished=""):
    env = {**os.environ, "TAGS": "\n".join(tags), "SELECT_ONLY": "1", "GITHUB_REF": ref, "UNPUBLISHED": unpublished}
    result = subprocess.run([str(ROOT / "scripts/check_released_chart.sh"), "/bin/true"], env=env, capture_output=True, text=True, check=True)
    return result.stdout.strip()


class ReleasedChartSelectionTests(unittest.TestCase):
    def test_no_release_yet(self):
        self.assertEqual(select([]), "")
        self.assertEqual(select(["not-a-version", "v1.0.0-rc1"]), "")

    def test_first_release_tag_run_has_no_released_chart(self):
        self.assertEqual(select(["v0.1.0"], "refs/tags/v0.1.0"), "")

    def test_later_tag_run_uses_the_previous_release(self):
        self.assertEqual(select(["v0.1.0", "v0.2.0", "v0.10.0"], "refs/tags/v0.10.0"), "0.2.0")

    def test_edge_run_uses_the_latest_release(self):
        self.assertEqual(select(["v0.1.0", "v0.10.0", "v0.9.3"], "refs/heads/main"), "0.10.0")
        self.assertEqual(select(["v0.1.0", "v0.10.0", "v0.9.3"]), "0.10.0")

    def test_unpublished_tags_are_never_selected(self):
        tags = ["v0.13.0", "v0.14.0", "v0.14.1", "v0.14.2"]
        self.assertEqual(select(tags, "refs/tags/v0.14.2", "0.14.0\n0.14.1"), "0.13.0")
        self.assertEqual(select(tags, "refs/heads/main", "0.14.0\n0.14.1"), "0.14.2")

    def test_the_repository_list_is_read_by_default(self):
        env = {**os.environ, "TAGS": "v0.13.0\nv0.14.0", "SELECT_ONLY": "1", "GITHUB_REF": ""}
        env.pop("UNPUBLISHED", None)
        result = subprocess.run([str(ROOT / "scripts/check_released_chart.sh"), "/bin/true"], env=env, capture_output=True, text=True, check=True)
        self.assertEqual(result.stdout.strip(), "0.13.0")


if __name__ == "__main__":
    unittest.main()
