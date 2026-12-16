"""Operator-only offline Node 24 worker for trusted, synthetic CodeBuild tests.

Run with a local Unix DOCKER_HOST and a preloaded pinned image. The simulator
keeps sole control of AWS routing, IAM, source validation and build history.
This helper accepts one inherited channel, no network listener or client flags.
"""

import os
from pathlib import Path
import secrets
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading

IMAGE = "node@sha256:a9f5f7c91a432850b2a8a7797adf5eadb6c733ceed61167806cee7ea7fbc29df"
UNAVAILABLE = 256
MAX_JOB_BYTES = 80 << 20
BOOT = """
test "$(/usr/local/bin/node --version)" = v24.19.0
/usr/bin/tar -xf -
cd /job/src
exec /usr/bin/timeout -k 1s 11s /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/job TMPDIR=/job /bin/sh -e /job/build.sh
"""


READ_BOOT = """
test "$(/usr/local/bin/node --version)" = v24.19.0
/usr/bin/head -c "$1" | /usr/bin/tar -xf -
cd /job/src
exec /usr/bin/timeout -k 1s 11s /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/job TMPDIR=/job /usr/local/bin/node -e "$2"
"""


def read_job(args, clean, archive, channel, job_id):
    script = Path(__file__).with_name("read.cjs").read_text()
    args = [*args[:-1], READ_BOOT, "worker", str(len(archive)), script]
    with subprocess.Popen(args, env=clean, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL) as child:
        timer = threading.Timer(10, child.kill)
        timer.start()
        try:
            child.stdin.write(archive)
            child.stdin.flush()
            for i in range(9):
                header = child.stdout.read(4)
                if not header:
                    return child.wait(timeout=1)
                size = int.from_bytes(header, "big")
                if len(header) != 4 or not 0 < size <= 16384 or i == 8:
                    raise OSError("Invalid local read request")
                data = child.stdout.read(size)
                if len(data) != size:
                    raise OSError("Incomplete local read request")
                channel.sendall(job_id + struct.pack("!H", 257) + header + data)
                reply = receive(channel, 6)
                n = int.from_bytes(reply[2:], "big")
                if not 0 < n <= 524288:
                    raise ValueError("Bad local read response length")
                child.stdin.write(reply + receive(channel, n))
                child.stdin.flush()
        finally:
            timer.cancel()
            if child.poll() is None:
                child.kill()


def execute(docker, clean, archive, reader=None):
    name = "tc-node-" + secrets.token_hex(16)
    args = [
        *docker, "run", "--pull", "never", "--rm", "--name", name, "-i",
        "--network", "none", "--read-only", "--log-driver", "none",
        "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
        "--user", "1000:1000", "--workdir", "/job",
        "--tmpfs", "/job:rw,nosuid,nodev,noexec,size=128m,mode=700,uid=1000,gid=1000",
        "--memory", "256m", "--memory-swap", "256m", "--cpus", "1",
        "--pids-limit", "32", "--ulimit", "nofile=128:128",
        "--entrypoint", "/bin/sh", IMAGE, "-ec", BOOT,
    ]
    silent = dict(env=clean, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        if reader:
            status = read_job(args, clean, archive, *reader)
        else:
            status = subprocess.run(args, input=archive, timeout=10, **silent).returncode
        if 0 <= status <= 255 and status not in (125, 126, 127):
            return status
    except (OSError, subprocess.TimeoutExpired):
        pass
    # A killed CLI may leave a container running. Remove only this job.
    # The guest also has a wall clock backstop if the engine becomes unavailable.
    try:
        subprocess.run([*docker, "rm", "-f", name], timeout=3, **silent)
    except (OSError, subprocess.TimeoutExpired):
        print("CodeBuild cleanup was not confirmed for " + name, file=sys.stderr)
    return UNAVAILABLE


def receive(channel, size):
    data = bytearray(size)
    rest = memoryview(data)
    while rest:
        n = channel.recv_into(rest)
        if not n:
            raise EOFError
        rest = rest[n:]
    return data


def serve(channel, docker, clean):
    while True:
        header = receive(channel, 20)
        size = struct.unpack("!I", header[16:])[0]
        reader = (channel, header[:16]) if size & 0x80000000 else None
        size &= 0x7fffffff
        if not 0 < size <= MAX_JOB_BYTES:
            raise ValueError("Invalid worker frame size")
        status = execute(docker, clean, receive(channel, size), reader)
        channel.sendall(header[:16] + struct.pack("!H", status))


def launch(args):
    host = os.environ.get("DOCKER_HOST", "")
    binary = shutil.which("docker")
    if not binary or not host.startswith("unix:///") or not Path(host[7:]).is_socket():
        raise SystemExit("A local Unix DOCKER_HOST and Docker CLI are required")
    if not args or any(x.lstrip("-").split("=")[0] == "codebuild-worker-fd" for x in args):
        raise SystemExit("Supply the simulator executable and its local route flags")
    parent, child = socket.socketpair()
    with tempfile.TemporaryDirectory() as tmp, parent, child:
        clean = {"PATH": "/usr/bin:/bin", "HOME": tmp}
        docker = [binary, "--config", tmp, "--host", host]
        if subprocess.run([*docker, "image", "inspect", IMAGE], env=clean, timeout=5,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode:
            raise SystemExit("Preload the pinned local Node 24 image before launch")
        fd = child.fileno()
        with subprocess.Popen([*args, "--codebuild-worker-fd", str(fd)],
                              env=clean, pass_fds=(fd,)) as simulator:
            child.close()

            def stop(*_):
                simulator.terminate()

            signal.signal(signal.SIGINT, stop)
            signal.signal(signal.SIGTERM, stop)
            try:
                serve(parent, docker, clean)
            except (EOFError, BrokenPipeError, ConnectionResetError):
                pass
            finally:
                parent.close()
                stop()
                try:
                    simulator.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    simulator.kill()
            return simulator.wait()


if __name__ == "__main__":
    sys.exit(launch(sys.argv[1:]))
