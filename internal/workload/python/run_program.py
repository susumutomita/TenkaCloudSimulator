"""Runs Python source as a program and ends the interpreter with its exit status."""
import atexit
import os
import sys
from os import _exit
from types import ModuleType

SOURCE = "/var/task/script.py"


def run(argv, context):
    status = 1
    try:
        status = program_status(argv, context)
        atexit._run_exitfuncs()
        sys.stderr.flush()
        sys.stdout.flush()
    finally:
        _exit(status & 0xFF)


def program_status(argv, context):
    # runpy would need a seekable file, which the read-only code mount is not.
    main = sys.modules["__main__"] = ModuleType("__main__")
    file, name, directory = SOURCE, "<string>", getattr(context, "directory", None)
    sys.argv = argv
    try:
        if directory:
            os.chdir(directory)
            # WASI has no file modes, and shutil.copy sets the one of the copy.
            os.chmod = lambda *path, **options: None
            sys.path.insert(0, "" if argv[0] == "-c" else directory)
            if argv[0] == "-m":
                import runpy
                sys.argv = argv[:1] + argv[2:]
                runpy._run_module_as_main(argv[1])
                return 0
        if argv[0] != "-c":
            if directory:
                file = os.path.abspath(argv[0])
                sys.path[0] = os.path.dirname(file)
            main.__file__ = name = file
        try:
            source = open(file, "rb")
        except OSError as error:
            print("python: can't open file %r: [Errno %d] %s" % (file, error.errno, error.strerror), file=sys.stderr)
            return 2
        with source:
            code = compile(source.read(), name, "exec")
        exec(code, main.__dict__)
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
