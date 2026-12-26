"""Prints the bytecode of the library modules that functions use most, one per line."""
import base64
import sys
from importlib.machinery import SourceFileLoader

LIBRARY = "/python/lib/python3.12/"
MODULES = """base64 collections contextlib copy csv dataclasses datetime decimal enum functools hashlib hmac
html http.server io itertools json logging math pathlib random re secrets socket sqlite3 string tempfile
threading time traceback typing urllib.error urllib.parse urllib.request uuid zipfile""".split()

compiled = {}


def keep(self, path, data, *, _mode=0o666):
    compiled[path] = bytes(data)


# The interpreter itself decides what belongs in __pycache__. Only the write,
# which the read-only library mount refuses, goes to the provider instead.
SourceFileLoader.set_data = keep
sys.dont_write_bytecode = False
for name in MODULES:
    __import__(name)
for module in list(sys.modules.values()):
    loader = getattr(module, "__loader__", None)
    if isinstance(loader, SourceFileLoader) and module.__cached__ not in compiled:
        loader.get_code(module.__spec__.name)  # Imported before this program began.
for path, data in compiled.items():
    if path.startswith(LIBRARY):
        print(path[len(LIBRARY):], base64.b64encode(data).decode())
