"""Exercise the workflow classifier on a real, local synthetic PR merge."""

import json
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
        self.registry(["pkg/main.go"])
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

    def registry(self, scope, version=1):
        self.write("formal/models.json")
        (self.repo / "formal/models.json").write_text(json.dumps({
            "version": version, "models": [{"id": "example", "source_scope": scope}],
        }))

    def commit(self):
        self.git("add", ".")
        self.git("commit", "-qm", "test")

    def merge(self, advance=False):
        self.commit()
        self.head = self.git("rev-parse", "HEAD")
        self.git("switch", "-q", "base")
        if advance:
            self.write("other.go")
            self.commit()
        self.git("merge", "--no-ff", "-qm", "merge", "pr")

    def skip_go(self, count, **override):
        env = dict(os.environ, GITHUB_BASE_REF="develop", BASE=self.base, PR_HEAD=self.head, CHANGED=str(count))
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

    def test_develop_advanced_after_event(self):
        self.init_repo()
        (self.repo / SOURCE).write_text("updated")
        self.registry(["pkg/main.go", SOURCE])
        self.merge(advance=True)
        self.assertTrue(self.skip_go(2))
        self.assertFalse(self.skip_go(2, BASE="0" * 40))
        self.assertFalse(self.skip_go(2, BASE=self.head))
        self.assertFalse(self.skip_go(2, PR_HEAD=self.base))
        self.assertFalse(self.skip_go(1))
        # The merged registry must independently pass the mapping check.
        self.registry(["pkg/main.go", SOURCE], version=2)
        self.git("commit", "-a", "--amend", "--no-edit", "-q")
        self.assertFalse(self.skip_go(2))
        # A same-size merge diff with different Rust paths is incomplete.
        self.git("restore", "--source=HEAD^1", "formal/models.json")
        self.write("rust/crates/aws/src/other.rs")
        self.git("add", ".")
        self.git("commit", "--amend", "--no-edit", "-q")
        self.assertFalse(self.skip_go(2))

    def test_advanced_base_preserves_go_inputs(self):
        for path in (
            "pkg/service.go", "scripts/formal_model_gate.py", "rust/generated/gcp-catalog/bindings.json",
            "rust/crates/aws/src/route53/capabilities.json", "unknown",
        ):
            with self.subTest(path=path):
                self.init_repo()
                self.write(path)
                self.merge(advance=True)
                self.assertFalse(self.skip_go(1))

    def test_rust_build(self):
        self.init_repo()
        paths = (
            "rust/Cargo.toml", "rust/Cargo.lock", "rust/crates/aws/Cargo.toml",
            "rust/crates/simulator/build.rs", "rust/crates/simulator/services.rs",
        )
        for path in paths:
            self.write(path)
        self.merge()
        self.assertTrue(self.skip_go(len(paths)))

    def test_only_exact_develop_target(self):
        self.init_repo()
        self.write("rust/crates/aws/src/new.rs")
        self.merge()
        for branch in ("main", "release", "Develop", "develop-next", ""):
            with self.subTest(branch=branch):
                self.assertFalse(self.skip_go(1, GITHUB_BASE_REF=branch))

    def test_generated_schema_requires_go(self):
        for name in ("unknown.sql", "default.sql", "startup.json", "source-only.json"):
            with self.subTest(name=name):
                self.init_repo()
                self.write("rust/crates/aws/src/new.rs")
                self.write("rust/generated/schema/" + name)
                self.merge()
                self.assertFalse(self.skip_go(2))

    def test_only_additive_mappings_for_changed_rust_files(self):
        for scope, version, allow in (
            (["pkg/main.go", SOURCE], 1, True),
            (["pkg/main.go", SOURCE], 2, False),
            ([SOURCE], 1, False),
            (["pkg/main.go", "pkg/test.go"], 1, False),
            (["pkg/main.go", "rust/crates/aws/src/other.rs"], 1, False),
        ):
            with self.subTest(scope=scope, version=version):
                self.init_repo()
                (self.repo / SOURCE).write_text("updated")
                self.registry(scope, version)
                self.merge()
                self.assertEqual(self.skip_go(2), allow)

    def test_mapping_alone(self):
        self.init_repo()
        self.registry(["pkg/main.go", SOURCE])
        self.merge()
        self.assertFalse(self.skip_go(1))

    def test_other_inputs(self):
        for path in (
            "pkg/main.go", "go.mod", "go.sum", "rust/generated/catalog/schema.json",
            "rust/crates/parity/Cargo.toml", "rust/parity/inventory.json",
            "rust/generated/catalog-patterns.jsonl", "rust/generated/schema/unknown.json",
            "formal/models.json", "scripts/formal_model_gate.py", "rust/.cargo/config.toml",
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
