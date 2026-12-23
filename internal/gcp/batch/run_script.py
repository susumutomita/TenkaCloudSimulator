"""Runs the script of one Batch task and ends the interpreter with its exit status."""
import atexit
import sys
from os import _exit
from types import ModuleType

SCRIPT = "/var/task/script.py"


def run(event, context):
    status = 1
    try:
        status = script_status()
        atexit._run_exitfuncs()
    finally:
        _exit(status & 0xFF)


def script_status():
    # runpy would need a seekable file, which the read-only code mount is not.
    main = sys.modules["__main__"] = ModuleType("__main__")
    main.__file__ = SCRIPT
    sys.argv = [SCRIPT]
    try:
        with open(SCRIPT, "rb") as source:
            code = compile(source.read(), SCRIPT, "exec")
        exec(code, main.__dict__)
    except SystemExit as end:
        if end.code is None:
            return 0
        return end.code if isinstance(end.code, int) else 1
    except BaseException:
        sys.excepthook(*sys.exc_info())
        return 1
    return 0
