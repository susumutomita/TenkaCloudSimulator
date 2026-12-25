"""Runs Python source as a server whose only client is the simulator.

The sandbox has no network, so this module puts a listener without one under the
socket module: accept() returns a connection that holds the request of the
client and collects what the program answers. http.server, socketserver and
wsgiref.simple_server run on it unchanged. Once the client has what it came for,
the next accept() ends the interpreter: a program that still serves has nothing
to catch or to clean up.
"""
import base64
import errno
import io
import json
import os
import socket
import socketserver
import sys
import time
from contextlib import suppress
from operator import index

from run_program import program_status

PEER = ("127.0.0.1", 40000)


class _Client:
    """Sends the request once or, as a health check, until one threshold is reached."""

    def __init__(self, event):
        self.port, self.limit, self.check = event["port"], event["limit"], event.get("check")
        self.request = base64.b64decode(event.get("request") or "")
        self.connection, self.passed, self.failed = None, 0, 0
        self.healthy, self.note = False, ""

    def connect(self, address):
        host, port = address[:2]
        if port != self.port:
            self.leave("The program listens on port %d and not on port %d." % (port, self.port))
        if host == "localhost" or host == "::1" or host.startswith("127."):
            self.leave("The program listens on a loopback address, which only the container itself reaches. Listen on 0.0.0.0.")
        if not self.request:
            self.healthy = True
            self.leave()
        if self.connection:
            if not self.check:
                self.leave()
            self.judge()
        self.connection = _Connection(self)
        return self.connection, PEER

    def leave(self, note=""):
        """Ends the interpreter with the result, in the frame that bootstrap.py writes."""
        self.note = note
        for stream in (sys.stdout, sys.stderr):
            with suppress(Exception):
                stream.flush()
        frame = "\n\x1eTCSIM_RESULT " + json.dumps({"payload": self.result(), "error": False}) + "\n"
        with open(1, "wb", closefd=False) as output:
            output.write(frame.encode())
        os._exit(0)

    def judge(self):
        """Counts the answer to the last health check."""
        seconds, status = time.monotonic() - self.connection.began, self.connection.status()
        if status != 200:
            note = "The program answered the health check with status %d." % status if status else "The program did not answer the health check."
        elif seconds > self.check["timeout"]:
            note = "The program answered the health check after %.1f seconds." % seconds
        else:
            note = ""
        self.passed, self.failed = (0, self.failed + 1) if note else (self.passed + 1, 0)
        self.healthy = self.passed >= self.check["healthy"]
        if self.healthy or self.failed >= self.check["unhealthy"]:
            self.leave(note)

    def result(self):
        answer = self.connection.sent if self.connection and not self.check else b""
        if self.connection and self.connection.full:
            answer, self.note = b"", "The program answered with more than %d bytes." % self.limit
        return {"answer": base64.b64encode(answer).decode(), "healthy": self.healthy, "note": self.note[:500]}


class _Socket:
    """What a server asks of a socket and has no effect here."""

    def setsockopt(self, *option):
        pass

    def settimeout(self, seconds):
        pass

    def setblocking(self, flag):
        pass

    def gettimeout(self):
        return None

    def fileno(self):
        return -1

    def close(self):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *error):
        self.close()


class _Connection(_Socket):
    def __init__(self, client):
        self.began, self.sent, self.full, self.limit = time.monotonic(), bytearray(), False, client.limit
        self.request, self._io_refs = io.BytesIO(client.request), 0

    makefile = socket.socket.makefile

    def _decref_socketios(self):
        self._io_refs -= 1

    def recv(self, size, flags=0):
        return self.request.read(size)

    def recv_into(self, buffer, size=0, flags=0):
        return self.request.readinto(memoryview(buffer)[:size or None])

    def send(self, data, flags=0):
        data = memoryview(data).cast("B")
        if self.full or len(self.sent) + len(data) > self.limit:
            self.full = True
            raise BrokenPipeError(errno.EPIPE, "The answer is larger than the simulator takes")
        self.sent += data
        return len(data)

    def sendall(self, data, flags=0):
        self.send(data)

    def getpeername(self):
        return PEER

    def shutdown(self, how):
        pass

    def status(self):
        line = bytes(self.sent[:16]).split(b" ")
        return int(line[1][:3]) if len(line) > 1 and line[0].startswith(b"HTTP/1.") and line[1][:3].isdigit() else 0


class _Ready:
    """Selects a listener, which always has its client or ends the program."""

    def __enter__(self):
        return self

    def __exit__(self, *error):
        pass

    def register(self, listener, events):
        pass

    def select(self, timeout=None):
        return [True]


def _install(client):
    class Listener(_Socket):
        def __init__(self, *kind, **options):
            self.address = ("", 0)

        def bind(self, address):
            self.address = (address[0], index(address[1]))

        def getsockname(self):
            return self.address

        def listen(self, backlog=0):
            pass

        def accept(self):
            return client.connect(self.address)

        def connect(self, address):
            raise OSError(errno.ENETUNREACH, "The sandbox has no network")

    socket.socket, socket.getfqdn = Listener, lambda name="": name or "localhost"
    socketserver._ServerSelector = _Ready
    # There is one request at a time and there are no threads.
    socketserver.ThreadingMixIn.process_request = socketserver.ThreadingMixIn.process_request_thread


def visit(event, context):
    client = _Client(event)
    _install(client)
    try:
        client.note = "The program ended with exit status %d." % (program_status(event["argv"], context) & 0xFF)
        client.healthy = False
        return client.result()
    finally:
        sys.stdout = sys.__stdout__
