"""Runs the functions of a function app inside the bounded sandbox.

The trusted provider adds this module to every deployed package. It offers the
part of the package azure.functions that HTTP, timer and queue functions need.
It is written for the simulator and holds no code of that package.
"""
import base64
import collections.abc
import datetime
import enum
import http
import importlib
import inspect
import json
import logging
import os
import sys
import threading
import time
import traceback
import types
import urllib.parse

ROOT = "/var/task"
PACKAGES = ROOT + "/.python_packages/lib/site-packages"


class AuthLevel(enum.Enum):
    FUNCTION = "function"
    ANONYMOUS = "anonymous"
    ADMIN = "admin"


HttpMethod = enum.Enum("HttpMethod", {name: name for name in ("GET", "POST", "DELETE", "HEAD", "PATCH", "PUT", "OPTIONS")})


def word(kind, value):
    """The text of a member of an enumeration, which can be given by its name."""
    if value is None or isinstance(value, kind):
        return value and value.value
    if isinstance(value, str) and value.upper() in kind.__members__:
        return kind[value.upper()].value
    raise KeyError("%r is not one of the names of %s: %s" % (value, kind.__name__, ", ".join(kind.__members__)))


class Headers(collections.abc.MutableMapping):
    """Header fields in their order. The case of a name does not matter."""

    def __init__(self, fields=()):
        self._fields = []
        for name, value in fields.items() if hasattr(fields, "items") else fields:
            self.add(name, value)

    def add(self, name, value):
        self._fields.append((str(name), str(value)))

    def get_all(self, name):
        return [value for field, value in self._fields if field.lower() == name.lower()]

    getlist = get_all

    def __getitem__(self, name):
        values = self.get_all(name)
        if not values:
            raise KeyError(name)
        return values[0]

    def __setitem__(self, name, value):
        self._fields = [field for field in self._fields if field[0].lower() != name.lower()]
        self.add(name, value)

    def __delitem__(self, name):
        self[name]
        self._fields = [field for field in self._fields if field[0].lower() != name.lower()]

    def __iter__(self):
        return iter({name.lower(): name for name, _ in self._fields}.values())

    def __len__(self):
        return len({name.lower() for name, _ in self._fields})


class Form(dict):
    def __init__(self, pairs):
        self._lists = {}
        for name, value in pairs:
            self._lists.setdefault(name, []).append(value)
        super().__init__((name, values[0]) for name, values in self._lists.items())

    def getlist(self, name):
        return list(self._lists.get(name, []))


class HttpRequest:
    def __init__(self, method, url, *, headers=None, params=None, route_params=None, body):
        self.method, self.url = method.upper(), url
        self.headers = Headers(headers or ())
        self.params = types.MappingProxyType(dict(params or {}))
        self.route_params = types.MappingProxyType(dict(route_params or {}))
        self._body = body.encode() if isinstance(body, str) else bytes(body or b"")

    def get_body(self):
        return self._body

    def get_json(self):
        return json.loads(self._body.decode("utf-8"))

    @property
    def form(self):
        media = self.headers.get("Content-Type", "").split(";")[0].strip().lower()
        if media == "multipart/form-data":
            raise NotImplementedError("the simulator does not read multipart forms")
        text = self._body.decode("utf-8", "replace") if media == "application/x-www-form-urlencoded" else ""
        return Form(urllib.parse.parse_qsl(text, keep_blank_values=True))


class HttpResponse:
    def __init__(self, body=None, *, status_code=None, headers=None, mimetype=None, charset=None):
        self.status_code = 200 if status_code is None else int(status_code)
        self.mimetype, self.charset = mimetype or "text/plain", charset or "utf-8"
        self.headers = Headers(headers or ())
        if isinstance(body, str):
            body = body.encode(self.charset)
        if body is not None and not isinstance(body, (bytes, bytearray)):
            raise TypeError("the body of a response is a str or bytes, not a %s" % type(body).__name__)
        self._body = bytes(body or b"")

    def get_body(self):
        return self._body


class QueueMessage:
    def __init__(self, *, id=None, body=None, pop_receipt=None, dequeue_count=None, expiration_time=None, insertion_time=None, time_next_visible=None):
        self.id, self.pop_receipt, self.dequeue_count = id, pop_receipt, dequeue_count
        self.expiration_time, self.insertion_time, self.time_next_visible = expiration_time, insertion_time, time_next_visible
        self._body = body.encode() if isinstance(body, str) else bytes(body or b"")

    def get_body(self):
        return self._body

    def get_json(self):
        return json.loads(self._body)


class TimerRequest:
    def __init__(self, *, past_due=False, schedule_status=None, schedule=None):
        self.past_due, self.schedule_status, self.schedule = past_due, schedule_status or {}, schedule or {}


class Out:
    """An output binding, which the function sets."""

    _value = None

    def __class_getitem__(cls, item):
        return cls

    def set(self, value):
        self._value = value

    def get(self):
        return self._value


class Context:
    def __init__(self, event=None):
        event = event or {}
        self.invocation_id, self.function_name, self.function_directory = event.get("id"), event.get("name"), event.get("directory")
        self.trace_context = types.SimpleNamespace(trace_parent="", trace_state="", attributes={})
        self.retry_context = None
        self.thread_local_storage = threading.local()
        self.thread_local_storage.invocation_id = self.invocation_id


class Registered:
    """A function with its trigger and its bindings."""

    def __init__(self, function):
        self.function, self.name, self.trigger, self.bindings = function, function.__name__, None, []

    def __call__(self, *args, **kwargs):
        return self.function(*args, **kwargs)

    def bind(self, trigger, kind, name, **members):
        binding = {"type": kind, "direction": "in" if trigger else "out", "name": name}
        binding.update((member, value) for member, value in members.items() if value is not None)
        if trigger:
            if self.trigger:
                raise ValueError("the function %s has two triggers" % self.name)
            self.trigger = binding
        self.bindings.append(binding)


class Blueprint:
    """Collects functions through its decorators."""

    def __init__(self):
        self._registered = []

    def __getattr__(self, name):
        raise AttributeError("the azure.functions module of the simulator has no decorator %s. It has function_name, route, timer_trigger, schedule, queue_trigger and queue_output." % name)

    def _decorator(self, change):
        def decorate(target):
            if not isinstance(target, Registered):
                if not callable(target):
                    raise ValueError("a decorator of a function app is for a function")
                target = Registered(target)
            if all(one is not target for one in self._registered):
                self._registered.append(target)
            change(target)
            return target
        return decorate

    def function_name(self, name):
        def change(target):
            target.name = name
        return self._decorator(change)

    def route(self, route=None, trigger_arg_name="req", binding_arg_name="$return", methods=None, auth_level=None, trigger_extra_fields=None, binding_extra_fields=None):
        methods = None if methods is None else [word(HttpMethod, one) for one in ([methods] if isinstance(methods, str) else methods)]

        def change(target):
            target.bind(True, "httpTrigger", trigger_arg_name, methods=methods, authLevel=word(AuthLevel, auth_level), route=route, **(trigger_extra_fields or {}))
            target.bind(False, "http", binding_arg_name, **(binding_extra_fields or {}))
        return self._decorator(change)

    def timer_trigger(self, arg_name, schedule, run_on_startup=None, use_monitor=None, data_type=None, **more):
        return self._decorator(lambda target: target.bind(True, "timerTrigger", arg_name, schedule=schedule, runOnStartup=run_on_startup, useMonitor=use_monitor, dataType=data_type, **more))

    schedule = timer_trigger

    def queue_trigger(self, arg_name, queue_name, connection, data_type=None, **more):
        return self._decorator(lambda target: target.bind(True, "queueTrigger", arg_name, queueName=queue_name, connection=connection, dataType=data_type, **more))

    def queue_output(self, arg_name, queue_name, connection, data_type=None, **more):
        return self._decorator(lambda target: target.bind(False, "queue", arg_name, queueName=queue_name, connection=connection, dataType=data_type, **more))


class FunctionApp(Blueprint):
    def __init__(self, http_auth_level=AuthLevel.FUNCTION):
        super().__init__()
        self.auth_level = word(AuthLevel, http_auth_level)

    def register_functions(self, functions):
        if isinstance(functions, FunctionApp) or not isinstance(functions, Blueprint):
            raise TypeError("register_functions takes a Blueprint")
        self._registered.extend(functions._registered)

    register_blueprint = register_functions


def missing(name):
    raise AttributeError("the azure.functions module of the simulator has no %s" % name)


provided = types.ModuleType("azure.functions")
provided.__dict__.update({one.__name__: one for one in (AuthLevel, HttpMethod, HttpRequest, HttpResponse, QueueMessage, TimerRequest, Out, Context, Blueprint, FunctionApp)}, __getattr__=missing)
package = types.ModuleType("azure")
package.__path__ = []
package.functions = provided
app = types.ModuleType("__app__")
app.__path__ = [ROOT]
sys.modules.update({"azure": package, "azure.functions": provided, "__app__": app})

LEVELS = {"DEBUG": "Debug", "INFO": "Information", "WARNING": "Warning", "ERROR": "Error", "CRITICAL": "Critical"}


class Log(logging.Handler):
    """Writes the messages of logging among those of print, in their order."""

    def emit(self, record):
        at = datetime.datetime.fromtimestamp(record.created, datetime.timezone.utc)
        print("%s [%s] %s" % (at.strftime("%Y-%m-%dT%H:%M:%S.") + "%03dZ" % (at.microsecond // 1000), LEVELS.get(record.levelname, record.levelname), self.format(record)), flush=True)


def check(name, function, bindings):
    """Compares the parameters of a function with the names of its bindings."""
    wanted = {binding["name"] for binding in bindings} - {"$return"}
    given = set(inspect.signature(function).parameters)
    if given - {"context"} != wanted - {"context"}:
        raise TypeError("the function %s has the parameters %s and the bindings %s" % (name, sorted(given), sorted(wanted)))
    return "context" in given and "context" not in wanted


def registered():
    main = importlib.import_module("function_app")
    apps = {id(value): value for value in vars(main).values() if isinstance(value, FunctionApp)}
    if len(apps) != 1:
        raise ValueError("function_app.py must have one FunctionApp at its top level, not %d" % len(apps))
    return apps.popitem()[1]


def index():
    found = []
    application = registered()
    for entry in application._registered:
        if not entry.trigger:
            raise ValueError("the function %s has no trigger" % entry.name)
        if entry.trigger["type"] == "httpTrigger":
            entry.trigger.setdefault("authLevel", application.auth_level)
        check(entry.name, entry.function, entry.bindings)
        found.append({"name": entry.name, "entry": entry.function.__name__, "bindings": entry.bindings})
    return {"functions": found}


def load(event):
    if event["module"] == "function_app":
        return next(entry.function for entry in registered()._registered if entry.name == event["name"])
    function = getattr(importlib.import_module("__app__." + event["module"]), event["entry"], None)
    if not callable(function):
        raise LookupError("the script of the function %s has no function %s" % (event["name"], event["entry"]))
    return function


def finish(coroutine):
    """Runs a coroutine. The usual event loop would need a socket."""
    import asyncio

    class Clock:
        def select(self, timeout):
            if timeout is None:
                raise RuntimeError("the function waits for something that cannot happen in the simulator")
            time.sleep(max(timeout, 0))
            return []

    class Loop(asyncio.BaseEventLoop):
        _selector = Clock()

        def _process_events(self, events):
            pass

        def _write_to_self(self):
            pass

    loop = Loop()
    asyncio.set_event_loop(loop)
    try:
        return loop.run_until_complete(coroutine)
    finally:
        loop.close()


def moment(seconds):
    return datetime.datetime.fromtimestamp(seconds, datetime.timezone.utc)


def trigger(kind, given):
    if kind == "httpTrigger":
        return HttpRequest(given["method"], given["url"], headers=given["headers"], params=given["params"], route_params=given["route"], body=base64.b64decode(given["body"]))
    if kind == "timerTrigger":
        return TimerRequest(past_due=given["IsPastDue"], schedule_status=given["ScheduleStatus"], schedule=given["Schedule"])
    return QueueMessage(id=given["id"], body=base64.b64decode(given["body"]), pop_receipt=given["receipt"], dequeue_count=given["dequeues"],
                        insertion_time=moment(given["inserted"]), expiration_time=moment(given["expires"]), time_next_visible=moment(given["visible"]))


def answer(value):
    """The HTTP response that a function returned or set."""
    if value is None:
        return {"status": 204, "headers": [], "body": ""}
    if isinstance(value, str):
        value = HttpResponse(value)
    if not isinstance(value, HttpResponse):
        raise TypeError("an HTTP function returns an HttpResponse or a str, not a %s" % type(value).__name__)
    if "Content-Type" not in value.headers:
        value.headers["Content-Type"] = value.mimetype + ("; charset=" + value.charset if value.mimetype.startswith("text/") else "")
    return {"status": value.status_code, "headers": [list(field) for field in value.headers._fields], "body": base64.b64encode(value.get_body()).decode()}


def messages(value):
    """The queue messages that a function returned or set."""
    if value is None:
        return []
    out = []
    for one in value if isinstance(value, collections.abc.Iterable) and not isinstance(value, (str, bytes, dict)) else [value]:
        if isinstance(one, QueueMessage):
            one = one.get_body()
        if not isinstance(one, (str, bytes)):
            raise TypeError("a queue message is a str, bytes or a QueueMessage, not a %s" % type(one).__name__)
        out.append(base64.b64encode(one.encode() if isinstance(one, str) else one).decode())
    return out


def call(event):
    function = load(event)
    arguments, outputs = {}, {}
    if check(event["name"], function, event["bindings"]):
        arguments["context"] = Context(event)
    for binding in event["bindings"]:
        if binding["direction"] == "out":
            outputs[binding["name"]] = binding["type"], Out()
        else:
            arguments[binding["name"]] = trigger(binding["type"], event["trigger"])
    arguments.update((name, out) for name, (_, out) in outputs.items() if name != "$return")
    value = function(**arguments)
    if inspect.isawaitable(value):
        value = finish(value)
    if "$return" in outputs:
        outputs["$return"][1].set(value)
    elif value is not None:
        raise RuntimeError("the function %s returned a value and has no binding $return" % event["name"])
    result = {"messages": {}}
    for name, (kind, out) in outputs.items():
        if kind == "http":
            result["response"] = answer(out.get())
        else:
            result["messages"][name] = messages(out.get())
    return result


def handle(event, context):
    root = logging.getLogger()
    root.addHandler(Log())
    root.setLevel(logging.INFO)
    os.environ.setdefault("AzureWebJobsScriptRoot", ROOT)
    sys.path.insert(1, PACKAGES)
    if event.get("index"):
        return index()
    try:
        return call(event)
    except BaseException as error:
        trace = error.__traceback__
        while trace and trace.tb_frame.f_code.co_filename == __file__:
            trace = trace.tb_next
        print("".join(traceback.format_exception(type(error), error, trace)), flush=True)
        return {"failed": "%s: %s" % (type(error).__name__, error)}
