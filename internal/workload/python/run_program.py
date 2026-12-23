"""Runs Python source as a program and ends the interpreter with its exit status."""
import atexit
import sys
from os import _exit
from types import ModuleType

SOURCE = "/var/task/script.py"


def run(argv, context):
    status = 1
    try:
        status = program_status(argv)
        atexit._run_exitfuncs()
        sys.stderr.flush()
        sys.stdout.flush()
    finally:
        _exit(status & 0xFF)


def program_status(argv, left=()):
    """The exit status of the program, or None when the exception left ended it."""
    # runpy would need a seekable file, which the read-only code mount is not.
    main = sys.modules["__main__"] = ModuleType("__main__")
    name = "<string>"
    if argv[0] != "-c":
        main.__file__ = name = SOURCE
    sys.argv = argv
    try:
        with open(SOURCE, "rb") as source:
            code = compile(source.read(), name, "exec")
        exec(code, main.__dict__)
    except left:
        return None
    except SystemExit as end:
        if end.code is None or isinstance(end.code, int):
            return end.code or 0
        print(end.code, file=sys.stderr)
        return 1
    except BaseException:
        kind, error, trace = sys.exc_info()
        sys.excepthook(kind, error, trace.tb_next)
        return 1
    return 0
