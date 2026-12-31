"""Exercise the workflow classifier on a real, local synthetic PR merge."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("go_test_scope.py").resolve()
SOURCE = "rust/crates/aws/src/service.rs"


class GoTestScope(unittest.TestCase):
    def init_repo(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo = Path(temp.name)
        self.git("init", "-q", "-b", "base")
        self.write(SOURCE)
        self.write("models/input.json")
        self.commit()
        self.base = self.git("rev-parse", "HEAD")
        self.git("switch", "-qc", "pr")

    def git(self, *args):
        return subprocess.check_output(
            ["git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", *args],
            cwd=self.repo, text=True,
        ).strip()

    def write(self, path):
        target = self.repo / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text("example")

    def commit(self):
        self.git("add", ".")
        self.git("commit", "-qm", "test")

    def merge(self):
        self.commit()
        self.head = self.git("rev-parse", "HEAD")
        self.git("switch", "-q", "base")
        self.git("merge", "--no-ff", "-qm", "merge", "pr")

    def skip_go(self, count, **override):
        env = dict(os.environ, BASE=self.base, PR_HEAD=self.head, CHANGED=str(count))
        result = subprocess.run(
            ["python3", "-I", SCRIPT], cwd=self.repo, env={**env, **override}, capture_output=True,
        )
        return result.returncode == 0

    def test_rust_requires_complete_matching_diff(self):
        self.init_repo()
        (self.repo / SOURCE).write_text("updated")
        self.write("rust/crates/aws/tests/sub/new.rs")
        self.merge()
        self.assertTrue(self.skip_go(2))
        self.assertFalse(self.skip_go(1))
        self.assertFalse(self.skip_go(""))
        self.assertFalse(self.skip_go(2, BASE=self.head))
        self.assertFalse(self.skip_go(2, PR_HEAD=self.base))
        (self.repo / ".git").rename(self.repo / "unavailable")
        self.assertFalse(self.skip_go(2))

    def test_other_inputs(self):
        for path in (
            "pkg/main.go", "go.mod", "rust/Cargo.lock", "rust/generated/catalog/schema.json",
            "rust/crates/parity/src/main.rs", "rust/crates/aws/src/fixtures/input.rs",
            "tools/awsmodels/versions.json", "test/fixtures/catalog-query/serializer.json",
            ".github/workflows/go-tests.yml", "test/ci/go_test_scope.py", "unknown",
            "rust/crates/aws/src/a\nb.rs",
        ):
            with self.subTest(path=path):
                self.init_repo()
                self.write("rust/crates/aws/src/new.rs")
                self.write(path)
                self.merge()
                self.assertFalse(self.skip_go(2))

    def test_rename_into_source(self):
        self.init_repo()
        (self.repo / "models/input.json").rename(self.repo / "rust/crates/aws/src/moved.rs")
        self.merge()
        self.assertFalse(self.skip_go(1))
        self.assertFalse(self.skip_go(2))


if __name__ == "__main__":
    unittest.main()
