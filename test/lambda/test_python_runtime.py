"""Tests internal/aws/provision/python_runtime.py with the threads of this Python.

Usage: python3 test/lambda/test_python_runtime.py
"""

import importlib
import importlib.util
import pathlib
import sys
import tempfile
import threading
import time
import unittest

SOURCE = pathlib.Path(__file__).resolve().parents[2] / 'internal/aws/provision/python_runtime.py'


def load():
    spec = importlib.util.spec_from_file_location('tenka_python', SOURCE, submodule_search_locations=[])
    module = sys.modules['tenka_python'] = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class RuntimeTest(unittest.TestCase):
    def setUp(self):
        saved = {name: threading.Timer.__dict__.get(name) for name in ('start', 'cancel', 'join', 'is_alive')}
        sleep, finders, modules = time.sleep, list(sys.meta_path), set(sys.modules)

        def restore():
            time.sleep, sys.meta_path[:] = sleep, finders
            for name, value in saved.items():
                if value is not None:
                    setattr(threading.Timer, name, value)
                elif name in threading.Timer.__dict__:
                    delattr(threading.Timer, name)
            for name in set(sys.modules) - modules:
                del sys.modules[name]
        self.addCleanup(restore)
        self.sleep = sleep
        self.compat = load()

    def test_threads_that_wait_stay_as_they_are(self):
        self.assertIs(time.sleep, self.sleep)
        self.assertNotIn('start', threading.Timer.__dict__)

    def test_a_timer_does_not_run_at_its_start(self):
        self.compat._delay_timers()
        ran = []
        timer = threading.Timer(60, ran.append, ['late'])
        timer.start()
        self.assertTrue(timer.is_alive())
        with self.assertRaises(RuntimeError):
            timer.start()
        timer.cancel()
        timer.join()
        self.assertFalse(timer.is_alive())
        self.assertEqual(ran, [])

    def test_timers_run_in_their_order_during_a_sleep(self):
        self.compat._delay_timers()
        ran = []
        for interval in (0.05, 0.01, 60):
            threading.Timer(interval, lambda interval=interval: ran.append(interval)).start()
        begin = time.monotonic()
        time.sleep(0.1)
        self.assertGreaterEqual(time.monotonic() - begin, 0.1)
        self.assertEqual(ran, [0.01, 0.05])

    def test_a_join_waits_for_the_timer_or_its_own_limit(self):
        self.compat._delay_timers()
        ran = []
        timer = threading.Timer(0.05, ran.append, ['x'])
        with self.assertRaises(RuntimeError):
            timer.join()
        timer.start()
        timer.join(0.01)
        self.assertEqual(ran, [])
        timer.join()
        self.assertEqual(ran, ['x'])
        self.assertFalse(timer.is_alive())

    def test_the_handler_is_the_one_of_the_function(self):
        with tempfile.TemporaryDirectory() as folder:
            root = pathlib.Path(folder)
            (root / 'probe_app').mkdir()
            (root / 'probe_app/__init__.py').write_text('')
            (root / 'probe_app/index.py').write_text('NAME = __name__\n')
            sys.path.insert(0, folder)
            self.addCleanup(sys.path.remove, folder)
            module = importlib.import_module('tenka_python.probe_app.index')
            self.assertIs(module, importlib.import_module('probe_app.index'))
            self.assertEqual((module.NAME, module.__spec__.name), ('probe_app.index', 'probe_app.index'))
            with self.assertRaises(ModuleNotFoundError) as missing:
                importlib.import_module('tenka_python.probe_missing')
            self.assertEqual(missing.exception.name, 'probe_missing')


if __name__ == '__main__':
    unittest.main()
