"""The standard http.client over the HTTP capability of the simulator.

The sandbox has no sockets. A connection hands the bytes of one request to the
host, which decides what they may reach, and reads the bytes of its answer.
"""
import base64 as _base64
import errno as _errno
import types as _types
from _simulator_bridge import call as _call

_STANDARD = '/python/lib/python3.12/http/client.py'
with open(_STANDARD, encoding='utf-8') as _source:
    exec(compile(_source.read(), _STANDARD, 'exec'), globals())

_MAX_BYTES = 40 << 10


def _ask(operation, target, **more):
    reply = _call({'service': 'http', 'operation': operation, **target, **more})
    error = reply.get('error')
    if error is None:
        return reply['result']
    if error['code'] == 'Refused':
        raise ConnectionRefusedError(_errno.ECONNREFUSED, error['message'])
    if error['code'] == 'Timeout':
        raise TimeoutError(error['message'])
    raise OSError(error['message'])


class _Socket:
    """What http.client uses of a socket: one exchange per response read."""

    def __init__(self, target, timeout):
        self._target, self._timeout, self._request = target, timeout, b''
        _ask('Connect', target)

    def sendall(self, data):
        self._request += bytes(data)
        if len(self._request) > _MAX_BYTES:
            raise OSError('An HTTP request from a local function may have at most 40 KiB')

    def makefile(self, *_args, **_kwargs):
        request, self._request = self._request, b''
        answer = _ask('Send', self._target, timeout=self._timeout,
                      request=_base64.b64encode(request).decode('ascii'))
        return io.BytesIO(_base64.b64decode(answer['response']))

    def settimeout(self, timeout):
        self._timeout = timeout or 0

    def setsockopt(self, *_args):
        pass

    def shutdown(self, _how):
        pass

    def close(self):
        pass


def _connect(self):
    if self._tunnel_host:
        raise ConnectionRefusedError(_errno.ECONNREFUSED, 'A local function has no proxy')
    timeout = self.timeout
    if timeout is socket._GLOBAL_DEFAULT_TIMEOUT:
        timeout = socket.getdefaulttimeout()
    self.sock = _Socket({'scheme': self._scheme, 'host': self.host.lower(), 'port': self.port}, timeout or 0)


HTTPConnection._scheme = 'http'
HTTPConnection.connect = _connect


class HTTPSConnection(HTTPConnection):
    """The host answers inside its own process, so there is no TLS to configure."""
    _scheme = 'https'
    default_port = HTTPS_PORT

    def __init__(self, host, port=None, *, context=None, **kwargs):
        super().__init__(host, port, **kwargs)


def _create_https_context(_http_version):
    return _types.SimpleNamespace()
