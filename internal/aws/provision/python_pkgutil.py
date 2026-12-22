"""pkgutil for Lambda functions in the AWS Emulator.

The emulator loads the packages of a function and its layers with a loader
that has no get_data, so pkgutil.get_data returned None for every file.
Everything else comes from the pkgutil module of the runtime.
"""

import os
import sys
from importlib import util

_spec = next(
    spec
    for finder in sys.meta_path
    if finder.__class__ is type
    for spec in [finder.find_spec("pkgutil")]
    if spec is not None
)
_runtime = util.module_from_spec(_spec)
_spec.loader.exec_module(_runtime)
globals().update({k: v for k, v in vars(_runtime).items() if not k.startswith("__")})
__all__ = _runtime.__all__


def get_data(package, resource):
    spec = util.find_spec(package)
    if spec is None or spec.loader is None:
        return None
    if hasattr(spec.loader, "get_data"):
        return _runtime.get_data(package, resource)
    module = sys.modules.get(package)
    if module is None:
        module = __import__(package, fromlist=["__name__"])
    if getattr(module, "__file__", None) is None:
        return None
    with open(os.path.join(os.path.dirname(module.__file__), *resource.split("/")), "rb") as file:
        return file.read()
