import hashlib
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
import zipfile

import prepare


class ProviderBuildTest(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        (self.root / "aws-provider").mkdir()
        (self.root / "aws-provider/Cargo.lock").touch()
        self.spec = self.root / "layer.json"
        self.archive = self.root / "data.zip"
        with zipfile.ZipFile(self.archive, "w") as out:
            out.writestr("python/example.py", "value = 7")
        self.descriptor = dict(
            arn="arn:aws:lambda:eu-west-1:012345678901:layer:sample:2",
            filename=self.archive.name,
            sha256=hashlib.sha256(self.archive.read_bytes()).hexdigest(),
        )
        self.spec.write_text(json.dumps(self.descriptor))

    def test_exact_version_is_included(self):
        prepare.router(self.root, [self.spec])
        output = self.root / "provider-plus"
        source = (output / "src/lib.rs").read_text()
        self.assertIn(self.descriptor["arn"], source)
        self.assertIn(self.descriptor["sha256"], source)
        self.assertEqual(self.archive.read_bytes(), (output / "layer-0.zip").read_bytes())

    def test_no_implicit_layer(self):
        prepare.router(self.root, [])
        source = (self.root / "provider-plus/src/lib.rs").read_text()
        self.assertNotIn("register_public_layer_archive", source)

    def test_duplicate_rejected(self):
        with self.assertRaisesRegex(ValueError, "Duplicate"):
            prepare.router(self.root, [self.spec, self.spec])

    def test_invalid_input_cannot_enter_generated_source(self):
        link = self.root / "link.zip"
        link.symlink_to(self.archive)
        for change in [
            dict(arn=self.descriptor["arn"][:-2]),
            dict(arn=self.descriptor["arn"] + '"'),
            dict(arn=self.descriptor["arn"][:-1] + "0"),
            dict(sha256="0" * 64),
            dict(filename="../data.zip"),
            dict(filename=str(self.archive)),
            dict(filename=link.name),
        ]:
            with self.subTest(change), self.assertRaises(ValueError):
                self.spec.write_text(json.dumps(self.descriptor | change))
                prepare.layer(self.spec, self.root / "bad.zip")
            self.assertFalse((self.root / "bad.zip").exists())


if __name__ == "__main__":
    unittest.main()
