"""Runs one InvokeAgentRuntime request in the sandbox, without a socket.

The simulator adds this file to the agent's ZIP. It takes the place of the
server part of the bedrock_agentcore package: the entry point runs as __main__,
app.run() answers the one request the simulator holds with the @app.entrypoint
function, and the interpreter then ends. Nothing survives to the next request.
"""
import enum
import importlib.machinery
import inspect
import json
import logging
import os
import sys
import types


class _Answered(BaseException):
    """Ends the agent's program: app.run() raises it once it has the answer."""


class _Refused(Exception):
    """Something of the service that the simulator does not have."""


_request = types.SimpleNamespace(payload=None, session=None, id=None)
_answer = {}


class PingStatus(str, enum.Enum):
    HEALTHY = "Healthy"
    HEALTHY_BUSY = "HealthyBusy"


class RequestContext:
    """session_id only: no request header or HTTP request reaches the agent."""

    def __init__(self, session_id=None):
        self.session_id, self.request_headers, self.request = session_id, None, None


class BedrockAgentCoreContext:
    """Identifiers of the request. There is no token service, so no token."""

    get_session_id = staticmethod(lambda: _request.session)
    get_request_id = staticmethod(lambda: _request.id)
    get_workload_access_token = staticmethod(lambda: None)
    get_oauth2_callback_url = staticmethod(lambda: None)
    get_request_headers = staticmethod(lambda: None)


class BedrockAgentCoreApp:
    def __init__(self, debug=False, lifespan=None, middleware=None):
        if lifespan or middleware:
            raise _Refused("The simulator runs no web server, so BedrockAgentCoreApp takes no lifespan or middleware.")
        self.debug, self._entrypoint, self._ping = debug, None, None
        self.logger = logging.getLogger("bedrock_agentcore.app")

    def __getattr__(self, name):
        raise AttributeError("The simulator's BedrockAgentCoreApp has entrypoint, ping, run and logger, not " + name + ".")

    def entrypoint(self, function):
        self._entrypoint = function
        function.run = self.run
        return function

    def ping(self, function):
        self._ping = function
        return function

    def get_current_ping_status(self):
        try:
            return PingStatus(self._ping()) if self._ping else PingStatus.HEALTHY
        except Exception:
            return PingStatus.HEALTHY

    def run(self, port=8080, host=None, **options):
        try:
            if self._entrypoint is None:
                raise _Refused("No function has the @app.entrypoint decorator.")
            _answer["body"] = _encode(_call(self._entrypoint))
            _answer["ping"] = self.get_current_ping_status().value
        except Exception as error:
            _answer["raised"] = _text(error)
        raise _Answered


def _call(function):
    parameters = list(inspect.signature(function).parameters)
    arguments = [_request.payload]
    if len(parameters) > 1 and parameters[1] == "context":
        arguments.append(RequestContext(_request.session))
    value = function(*arguments)
    if inspect.iscoroutine(value):
        value = _wait(value)
    if inspect.isgenerator(value) or inspect.isasyncgen(value):
        raise _Refused("The entrypoint returned a generator, and the simulator serves no streaming response.")
    return value


def _encode(value):
    try:
        text = json.dumps(value, ensure_ascii=False, allow_nan=False)
        text.encode()  # refuses a lone surrogate
        return text
    except (TypeError, ValueError) as error:
        raise _Refused("The entrypoint returned a value that JSON cannot carry: " + str(error)) from None


def _wait(coroutine):
    """Runs a coroutine on an event loop that has timers but no sockets."""
    import asyncio
    import selectors
    import time

    class Timers(selectors.SelectSelector):
        def select(self, timeout=None):
            if timeout is None:
                raise _Refused("The entrypoint waits for something that cannot arrive in the sandbox.")
            time.sleep(max(timeout, 0))
            return []

    class Loop(asyncio.SelectorEventLoop):
        def __init__(self):
            super().__init__(Timers())

        def _make_self_pipe(self):
            pass

        _close_self_pipe = _write_to_self = _make_self_pipe

    loop = Loop()
    asyncio.set_event_loop(loop)
    return loop.run_until_complete(coroutine)


def _text(error):
    return (str(error) if isinstance(error, _Refused) else type(error).__name__ + ": " + str(error))[:1000]


def _install():
    """Offers the public names under the module names of the real package."""
    names = {"BedrockAgentCoreApp": BedrockAgentCoreApp, "BedrockAgentCoreContext": BedrockAgentCoreContext,
             "RequestContext": RequestContext, "PingStatus": PingStatus}
    for name in ("", ".runtime", ".runtime.app", ".runtime.context", ".runtime.models"):
        module = types.ModuleType("bedrock_agentcore" + name)
        module.__dict__.update(names)
        sys.modules[module.__name__] = module
        parent, _, child = module.__name__.rpartition(".")
        if parent:
            setattr(sys.modules[parent], child, module)


def handle(payload, context):
    _install()
    _request.payload, _request.session, _request.id = payload, context.session_id, context.request_id
    path = "/var/task/" + context.entry_point
    sys.path.insert(0, os.path.dirname(path))
    sys.argv = [path]
    # runpy would try the file as a ZIP first and needs a seekable file for it.
    loader = importlib.machinery.SourceFileLoader("__main__", path)
    program = sys.modules["__main__"] = types.ModuleType("__main__")
    program.__file__, program.__loader__ = path, loader
    try:
        exec(loader.get_code("__main__"), program.__dict__)
        _answer.setdefault("ended", "The entry point ended without calling app.run().")
    except _Answered:
        pass
    except BaseException as error:
        _answer["ended"] = _text(error)
    return _answer
