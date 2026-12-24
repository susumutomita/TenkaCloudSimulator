"""Tests internal/aws/provision/python_pkgutil.py against the pkgutil of this Python.

Usage: python3 test/lambda/test_pkgutil.py
"""

import importlib.util
import pathlib
import pkgutil as runtime
import shutil
import subprocess
import sys
import tempfile
import unittest

SOURCE = pathlib.Path(__file__).resolve().parents[2] / 'internal/aws/provision/python_pkgutil.py'
PACKAGES = ('probe_pkg', 'probe_pkg/inner')


class Loader:
    """Loads a package as the AWS Emulator does: it has no get_data."""

    def __init__(self, path):
        self.path = path

    def create_module(self, spec):
        return None

    def exec_module(self, module):
        module.__file__ = str(self.path)
        exec(compile(self.path.read_text(), str(self.path), 'exec'), module.__dict__)


class LoaderWithData(Loader):
    def get_data(self, path):
        return b'from the loader'


class Finder:
    def __init__(self, root, loader):
        self.root, self.loader = root, loader

    def find_spec(self, name, path=None, target=None):
        file = self.root / name.replace('.', '/') / '__init__.py'
        if not file.is_file():
            return None
        return importlib.util.spec_from_file_location(
            name, file, loader=self.loader(file), submodule_search_locations=[str(file.parent)])


def load():
    spec = importlib.util.spec_from_file_location('tenka_pkgutil', SOURCE)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class PkgutilTest(unittest.TestCase):
    def setUp(self):
        self.compat = load()
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = pathlib.Path(folder.name)
        for name in PACKAGES:
            (self.root / name).mkdir()
            (self.root / name / '__init__.py').write_text('')
            (self.root / name / 'data.json').write_bytes(name.encode())

    def use(self, loader):
        finder = Finder(self.root, loader)
        sys.meta_path.insert(0, finder)
        self.addCleanup(sys.meta_path.remove, finder)
        for name in PACKAGES:
            self.addCleanup(sys.modules.pop, name.replace('/', '.'), None)

    def test_reads_the_files_of_a_package(self):
        self.use(Loader)
        self.assertIsNone(runtime.get_data('probe_pkg', 'data.json'))
        for package, resource, want in (
                ('probe_pkg', 'data.json', b'probe_pkg'),
                ('probe_pkg', 'inner/data.json', b'probe_pkg/inner'),
                ('probe_pkg', '/data.json', b'probe_pkg'),
                ('probe_pkg.inner', 'data.json', b'probe_pkg/inner')):
            self.assertEqual(self.compat.get_data(package, resource), want)

    def test_a_missing_file_is_an_error(self):
        self.use(Loader)
        with self.assertRaises(FileNotFoundError):
            self.compat.get_data('probe_pkg', 'missing.json')

    def test_an_unknown_package_has_no_data(self):
        self.assertIsNone(self.compat.get_data('probe_missing', 'data.json'))

    def test_a_package_without_a_file_has_no_data(self):
        class Fileless(Loader):
            def exec_module(self, module):
                del module.__file__

        self.use(Fileless)
        self.assertIsNone(self.compat.get_data('probe_pkg', 'data.json'))

    def test_a_loader_that_has_get_data_answers(self):
        self.use(LoaderWithData)
        self.assertEqual(self.compat.get_data('probe_pkg', 'data.json'), b'from the loader')

    def test_the_rest_is_the_module_of_the_runtime(self):
        self.assertEqual(self.compat.__all__, runtime.__all__)
        self.assertIsNot(self.compat.get_data, runtime.get_data)
        for name in set(runtime.__all__) - {'get_data'}:
            ours, original = getattr(self.compat, name), getattr(runtime, name)
            self.assertEqual((ours.__module__, ours.__qualname__), (original.__module__, original.__qualname__))
        self.assertEqual([m.name for m in self.compat.iter_modules()], [m.name for m in runtime.iter_modules()])
        self.assertEqual(self.compat.__spec__.origin, str(SOURCE))

    def test_the_module_of_the_layer_is_not_the_one_of_the_runtime(self):
        # The emulator finds the files of a layer with an instance of its own finder.
        class LayerFinder:
            def find_spec(self, name, path=None, target=None):
                raise AssertionError(name)

        finder = LayerFinder()
        sys.meta_path.insert(0, finder)
        self.addCleanup(sys.meta_path.remove, finder)
        self.assertEqual(load().walk_packages.__module__, 'pkgutil')


    def test_a_new_interpreter_imports_it_by_its_name(self):
        layer = self.root / 'layer'
        layer.mkdir()
        shutil.copy(SOURCE, layer / 'pkgutil.py')
        (self.root / 'link').symlink_to(layer)
        program = (
            'import pkgutil, sys\n'
            'assert pkgutil.__file__.endswith("/pkgutil.py") and pkgutil.__file__ != sys.argv[1], pkgutil.__file__\n'
            'assert pkgutil.walk_packages.__code__.co_filename == sys.argv[1], pkgutil.walk_packages.__code__\n'
            'assert "probe_pkg" in [m.name for m in pkgutil.iter_modules()]\n'
            'print(pkgutil.get_data("probe_pkg", "data.json").decode())\n')
        for path in (layer, self.root / 'link'):
            result = subprocess.run(
                [sys.executable, '-S', '-B', '-c', program, runtime.__file__],
                env={'PYTHONPATH': f'{path}:{self.root}'}, capture_output=True, text=True, timeout=60)
            self.assertEqual((result.stdout, result.stderr), ('probe_pkg\n', ''))


if __name__ == '__main__':
    unittest.main()
