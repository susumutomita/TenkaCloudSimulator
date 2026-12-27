"""Loads the module of a Python function in the AWS Emulator.

The emulator runs a thread to its end inside Thread.start, and a wait with a
time limit returns at once. A threading.Timer ran at its start for this reason,
so code that watches its own time limit saw it exceeded. Here a timer waits for
its time. It runs when the function sleeps past that time or joins the timer.

The handler tenka_python/index.handler is the handler index.handler with this
package loaded first. AWS CloudFormation in the emulator names the file of inline
code after the handler, so that file is tenka_python/index.py in the function.
"""

import _thread
import importlib
import os
import sys
import threading
import time
from importlib.machinery import ModuleSpec
from types import ModuleType

_sleep = time.sleep
_waiting = []


def _load(name):
    path = os.path.join(os.environ.get("LAMBDA_TASK_ROOT", "/var/task"), __name__, name + ".py")
    if not os.path.isfile(path):
        return importlib.import_module(name)
    # The emulator finds modules in its own list of files, not in sys.path.
    with open(path, encoding="utf-8") as file:
        source = file.read()
    module = ModuleType(name)
    module.__file__ = path
    module.__spec__ = ModuleSpec(name, None, origin=path)
    sys.modules[name] = module
    exec(compile(source, path, "exec"), module.__dict__)
    return module


class _Function:
    """Finds a module of the function under the name of this package."""

    @staticmethod
    def find_spec(name, path=None, target=None):
        if name.startswith(__name__ + "."):
            return ModuleSpec(name, _Function, is_package=True)
        return None

    @staticmethod
    def create_module(spec):
        module = _load(spec.name[len(__name__) + 1 :])
        spec.loader_state = module.__spec__
        return module

    @staticmethod
    def exec_module(module):
        module.__spec__ = module.__spec__.loader_state


def _limits_a_wait():
    lock = _thread.allocate_lock()
    lock.acquire()
    return not lock.acquire(True, 0.001)


def _run_until(end):
    while due := min((t for t in _waiting if t.due <= end), key=lambda t: t.due, default=None):
        _sleep(max(0, due.due - time.monotonic()))
        _waiting.remove(due)
        due.interval = 0
        threading.Thread.start(due)


def _delay_timers():
    timer = threading.Timer
    cancel, is_alive, join = timer.cancel, timer.is_alive, timer.join

    def start(self):
        if hasattr(self, "due"):
            raise RuntimeError("threads can only be started once")
        self.due = time.monotonic() + self.interval
        _waiting.append(self)

    def stop(self):
        cancel(self)
        if self in _waiting:
            _waiting.remove(self)

    def wait(self, timeout=None):
        if self in _waiting:
            end = self.due if timeout is None else time.monotonic() + max(0, timeout)
            time.sleep(max(0, min(end, self.due) - time.monotonic()))
            _run_until(end)
        if not hasattr(self, "due") or self._started.is_set():
            join(self, timeout)

    def sleep(seconds):
        if not _waiting:
            return _sleep(seconds)
        end = time.monotonic() + seconds
        _run_until(end)
        _sleep(max(0, end - time.monotonic()))

    timer.start, timer.cancel, timer.join = start, stop, wait
    timer.is_alive = lambda self: self in _waiting or is_alive(self)
    time.sleep = sleep


sys.meta_path.insert(0, _Function)
if not _limits_a_wait():
    _delay_timers()
