"""Calls a function of the deployed main.py inside the bounded sandbox.

The trusted provider adds this module to every deployed source. It offers the
part of the Functions Framework, Flask, MarkupSafe and CloudEvents that a
function needs to read a request and to answer it. It is written for the
simulator and holds no code of those packages.
"""
import base64
import datetime
import html
import http
import http.cookies
import importlib
import json
import sys
import types
import urllib.parse
import uuid

registered = {}


class MultiDict(dict):
    """The first value of each key, and all of them through getlist."""

    def __init__(self, pairs):
        self._lists = {}
        for key, value in pairs:
            self._lists.setdefault(key, []).append(value)
        super().__init__((key, values[0]) for key, values in self._lists.items())

    def get(self, key, default=None, type=None):
        if key not in self:
            return default
        try:
            return self[key] if type is None else type(self[key])
        except (ValueError, TypeError):
            return default

    def getlist(self, key):
        return list(self._lists.get(key, []))

    def to_dict(self, flat=True):
        return dict(self) if flat else {key: list(values) for key, values in self._lists.items()}


class Headers:
    """Header fields in their order. The case of a name does not matter."""

    def __init__(self, fields=()):
        self._fields = []
        for name, value in fields.items() if hasattr(fields, "items") else fields:
            for one in value if isinstance(value, (list, tuple)) else [value]:
                self.add(name, one)

    def add(self, name, value):
        self._fields.append((str(name), str(value)))

    def getlist(self, name):
        return [value for field, value in self._fields if field.lower() == name.lower()]

    def get(self, name, default=None, type=None):
        values = self.getlist(name)
        try:
            return default if not values else values[0] if type is None else type(values[0])
        except (ValueError, TypeError):
            return default

    def __getitem__(self, name):
        values = self.getlist(name)
        if not values:
            raise KeyError(name)
        return values[0]

    def __delitem__(self, name):
        self._fields = [field for field in self._fields if field[0].lower() != name.lower()]

    def __setitem__(self, name, value):
        del self[name]
        self.add(name, value)

    def __contains__(self, name):
        return bool(self.getlist(name))

    def __iter__(self):
        return iter(self._fields)

    def __len__(self):
        return len(self._fields)

    def items(self):
        return iter(self._fields)

    def keys(self):
        return (name for name, _ in self._fields)

    def values(self):
        return (value for _, value in self._fields)


class Aborted(Exception):
    """Ends a function with a response of its own."""

    def __init__(self, response):
        super().__init__("%d %s" % (response.status_code, reason(response.status_code)))
        self.response, self.code = response, response.status_code


def reason(code):
    try:
        return http.HTTPStatus(code).phrase
    except ValueError:
        return "Unknown"


def is_json(mimetype):
    return mimetype == "application/json" or mimetype.startswith("application/") and mimetype.endswith("+json")


class Request:
    def __init__(self, event):
        self.method, self.path, self.scheme, self.host = event["method"], event["path"], event["scheme"], event["host"]
        self.base_url = event["url"]
        self.query_string = event["query"].encode()
        self.remote_addr = event["remoteAddr"]
        self.headers = Headers(event["headers"])
        self.data = base64.b64decode(event["body"])
        self.content_type = self.headers.get("Content-Type")
        self.mimetype = (self.content_type or "").split(";")[0].strip().lower()
        self.content_length = len(self.data)
        self.args = MultiDict(urllib.parse.parse_qsl(event["query"], keep_blank_values=True))
        form = self.data.decode("utf-8", "replace") if self.mimetype == "application/x-www-form-urlencoded" else ""
        self.form = MultiDict(urllib.parse.parse_qsl(form, keep_blank_values=True))
        self.values = MultiDict([(key, value) for source in (self.args, self.form) for key, values in source.to_dict(False).items() for value in values])
        self.cookies = {}
        for field in self.headers.getlist("Cookie"):
            self.cookies.update((name, morsel.value) for name, morsel in http.cookies.SimpleCookie(field).items())
        self.is_json = is_json(self.mimetype)

    def __getattr__(self, name):
        raise AttributeError("the request of the simulator has no " + name)

    @property
    def full_path(self):
        return self.path + "?" + self.query_string.decode()

    @property
    def url(self):
        return self.base_url + ("?" + self.query_string.decode() if self.query_string else "")

    @property
    def json(self):
        return self.get_json()

    def get_data(self, cache=True, as_text=False, parse_form_data=False):
        return self.data.decode("utf-8", "replace") if as_text else self.data

    def get_json(self, force=False, silent=False, cache=True):
        if not force and not self.is_json:
            return None if silent else abort(415, "The Content-Type of the request is not application/json.")
        try:
            return json.loads(self.data)
        except ValueError:
            return None if silent else abort(400, "The body of the request is not JSON.")


class Response:
    default_mimetype = "text/html"

    def __init__(self, response=None, status=None, headers=None, mimetype=None, content_type=None):
        self.headers = Headers(headers or ())
        self.set_data(b"" if response is None else response if isinstance(response, (str, bytes, bytearray))
                      else b"".join(part.encode() if isinstance(part, str) else bytes(part) for part in response))
        self.status = 200 if status is None else status
        if content_type is None and (mimetype or "Content-Type" not in self.headers):
            content_type = mimetype or self.default_mimetype
            if content_type.startswith("text/"):
                content_type += "; charset=utf-8"
        if content_type is not None:
            self.headers["Content-Type"] = content_type

    @property
    def status(self):
        return "%d %s" % (self.status_code, reason(self.status_code))

    @status.setter
    def status(self, value):
        self.status_code = int(value.split()[0]) if isinstance(value, str) else int(value)

    @property
    def data(self):
        return self._data

    @data.setter
    def data(self, value):
        self.set_data(value)

    def set_data(self, value):
        self._data = value.encode() if isinstance(value, str) else bytes(value)

    def get_data(self, as_text=False):
        return self._data.decode() if as_text else self._data

    @property
    def content_type(self):
        return self.headers.get("Content-Type")

    @content_type.setter
    def content_type(self, value):
        self.headers["Content-Type"] = value

    @property
    def mimetype(self):
        return (self.content_type or "").split(";")[0].strip()


def plain(value):
    if isinstance(value, (datetime.date, datetime.datetime)):
        return value.isoformat()
    if isinstance(value, uuid.UUID):
        return str(value)
    raise TypeError("an object of the type %s cannot be written as JSON" % type(value).__name__)


def jsonify(*args, **kwargs):
    if args and kwargs:
        raise TypeError("jsonify takes values or names, not both")
    value = kwargs or (args[0] if len(args) == 1 else list(args) or {})
    return Response(json.dumps(value, default=plain, sort_keys=True, separators=(",", ":")) + "\n", mimetype="application/json")


def make_response(value=""):
    status = headers = None
    if isinstance(value, tuple):
        if len(value) == 3:
            value, status, headers = value
        elif len(value) == 2:
            value, other = value
            if isinstance(other, (Headers, dict, list, tuple)):
                headers = other
            else:
                status = other
        else:
            raise TypeError("a tuple must be (body, status, headers), (body, status) or (body, headers)")
    if value is None:
        raise TypeError("the function returned None, which is not a response")
    if isinstance(value, (dict, list)):
        value = jsonify(value)
    elif isinstance(value, (str, bytes, bytearray, types.GeneratorType)):
        value = Response(value)
    elif not isinstance(value, Response):
        raise TypeError("the function returned a %s, which is not a response" % type(value).__name__)
    if status is not None:
        value.status = status
    given = Headers(headers or ())
    for name in {name.lower() for name in given.keys()}:
        del value.headers[name]
    for name, one in given:
        value.headers.add(name, one)
    return value


def abort(code, description=None):
    if isinstance(code, Response):
        raise Aborted(code)
    text = reason(code)
    raise Aborted(Response("<!doctype html>\n<html lang=en>\n<title>%d %s</title>\n<h1>%s</h1>\n<p>%s</p>\n" % (code, text, text, html.escape(str(description or text))), code))


class CloudEvent:
    def __init__(self, attributes, data=None):
        self._attributes = {"specversion": "1.0", "id": str(uuid.uuid4()), "time": datetime.datetime.now(datetime.timezone.utc).isoformat()}
        self._attributes.update((name.lower(), value) for name, value in attributes.items())
        for name in ("source", "type"):
            if name not in self._attributes:
                raise ValueError("a CloudEvent needs the attribute " + name)
        self.data = data

    def __getitem__(self, name):
        return self._attributes[name]

    def __contains__(self, name):
        return name in self._attributes

    def __iter__(self):
        return iter(self._attributes)

    def __len__(self):
        return len(self._attributes)

    def get(self, name, default=None):
        return self._attributes.get(name, default)

    def get_attributes(self):
        return types.MappingProxyType(self._attributes)

    def get_data(self):
        return self.data


def json_or_raw(data):
    try:
        return json.loads(data)
    except ValueError:
        try:
            return data.decode()
        except ValueError:
            return data


def received(request):
    """Reads a CloudEvent in the binary or the structured mode of its HTTP binding."""
    if request.mimetype == "application/cloudevents+json":
        attributes = request.get_json()
        if not isinstance(attributes, dict):
            abort(400, "A structured CloudEvent is a JSON object.")
        data = attributes.pop("data", None)
        if "data_base64" in attributes:
            data = base64.b64decode(attributes.pop("data_base64"))
    else:
        attributes = {name[3:].lower(): urllib.parse.unquote(value) for name, value in request.headers if name.lower().startswith("ce-")}
        if request.content_type:
            attributes["datacontenttype"] = request.content_type
        data = json_or_raw(request.data) if request.data else None
    if not {"specversion", "id", "source", "type"} <= attributes.keys():
        abort(400, "The request is not a CloudEvent. It needs ce-specversion, ce-id, ce-source and ce-type, or a structured event.")
    return CloudEvent(attributes, data)


def register(kind):
    def decorator(function):
        registered[function.__name__] = kind, function
        return function
    return decorator


def module(name, **members):
    made = types.ModuleType(name)
    made.__dict__.update(members)
    sys.modules[name] = made
    return made


module("functions_framework", http=register("http"), cloud_event=register("cloudevent"))
module("flask", Request=Request, Response=Response, abort=abort, jsonify=jsonify, make_response=make_response)
module("markupsafe", escape=lambda value: html.escape(str(value)).replace("&#x27;", "&#39;").replace("&quot;", "&#34;"))
module("cloudevents", __path__=[], http=module("cloudevents.http", CloudEvent=CloudEvent))


def load(names, kind):
    main = importlib.import_module("main")
    for name in names:
        if name in registered:
            return registered[name]
        function = getattr(main, name, None)
        if callable(function) and not isinstance(function, type):
            return kind, function
    raise LookupError("main.py has no function " + " or ".join(names))


def handle(event, context):
    kind, function = load(event["names"], event["kind"])
    if event.get("check"):
        return {"kind": kind, "name": next(name for name in event["names"] if name in registered or hasattr(sys.modules["main"], name))}
    request = Request(event)
    try:
        if kind == "cloudevent":
            function(received(request))
            response = Response("OK")
        else:
            response = make_response(function(request))
    except Aborted as error:
        response = error.response
    return {"status": response.status_code, "headers": [list(field) for field in response.headers], "body": base64.b64encode(response.data).decode()}
