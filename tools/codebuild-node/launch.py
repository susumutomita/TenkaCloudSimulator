"""Operator-only offline Node 24 worker for trusted, synthetic CodeBuild tests.

Run with a local Unix DOCKER_HOST and a preloaded pinned image. The simulator
keeps sole control of AWS routing, IAM, source validation and build history.
The helper owns the channels and never opens a network listener.
"""

import contextlib
import os
from pathlib import Path
import re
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
MAX_OBJECT_BYTES = 16 << 20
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
exec /usr/bin/timeout -k 1s 11s /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/job TMPDIR=/job /usr/local/bin/node -e "$2" "$3" "$4"
"""


def read_job(args, clean, archive, channel, job_id, install):
    script = Path(__file__).with_name("read.cjs").read_text()
    args = [*args[:-1], READ_BOOT, "worker", str(len(archive)), script,
            "sdk" if channel else "offline", "install" if install else "build"]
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
                length = int.from_bytes(header, "big")
                if install and length == 0x40000000:
                    status = child.wait(timeout=1)
                    if 1 <= status <= 255 and status not in (125, 126, 127):
                        return 512 + status
                    return UNAVAILABLE
                if not channel:
                    raise OSError("SDK channel is disabled")
                obj = length & 0x80000000
                size = length & 0x7fffffff
                limit = MAX_OBJECT_BYTES + 2048 if obj else 16384
                if len(header) != 4 or not 0 < size <= limit or i == 8:
                    raise OSError("Invalid local read request")
                data = child.stdout.read(size)
                if len(data) != size:
                    raise OSError("Incomplete local read request")
                channel.sendall(job_id + struct.pack("!H", 257) + header + data)
                reply = receive(channel, 6)
                n = int.from_bytes(reply[2:], "big")
                if not 0 < n <= (MAX_OBJECT_BYTES + 1 if obj else 524288):
                    raise ValueError("Bad local read response length")
                child.stdin.write(reply + receive(channel, n))
                child.stdin.flush()
        finally:
            timer.cancel()
            if child.poll() is None:
                child.kill()


def execute(docker, clean, archive, reader=None, image=IMAGE):
    name = "tc-node-" + secrets.token_hex(16)
    args = [
        *docker, "run", "--pull", "never", "--rm", "--name", name, "-i",
        "--network", "none", "--read-only", "--no-healthcheck", "--log-driver", "none",
        "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
        "--user", "1000:1000", "--workdir", "/job",
        "--tmpfs", "/job:rw,nosuid,nodev,noexec,size=128m,mode=700,uid=1000,gid=1000",
        "--memory", "256m", "--memory-swap", "256m", "--cpus", "1",
        "--pids-limit", "32", "--ulimit", "nofile=128:128",
        "--entrypoint", "/bin/sh", image, "-ec", BOOT,
    ]
    silent = dict(env=clean, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        if reader:
            status = read_job(args, clean, archive, *reader)
        else:
            status = subprocess.run(args, input=archive, timeout=10, **silent).returncode
        if 513 <= status <= 767 or 0 <= status <= 255 and status not in (125, 126, 127):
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


def serve(channel, docker, clean, image):
    while True:
        header = receive(channel, 20)
        size = struct.unpack("!I", header[16:])[0]
        sdk, install = size & 0x80000000, size & 0x40000000
        reader = (channel if sdk else None, header[:16], install) if sdk or install else None
        size &= 0x3fffffff
        if not 0 < size <= MAX_JOB_BYTES:
            raise ValueError("Invalid worker frame size")
        status = execute(docker, clean, receive(channel, size), reader, image)
        channel.sendall(header[:16] + struct.pack("!H", status))


def serve_worker(channel, docker, clean, image):
    with channel:
        try:
            serve(channel, docker, clean, image)
        except (EOFError, BrokenPipeError, ConnectionResetError):
            pass


def worker_image(args):
    """Only the operator selects a local immutable image, never a project."""
    selectors = [arg for arg in args[1:] if arg.startswith("--codebuild-node-image=")]
    if not selectors:
        return IMAGE
    image = selectors[0].split("=", 1)[1]
    if len(selectors) != 1 or not re.fullmatch(r"sha256:[0-9a-f]{64}", image):
        raise SystemExit("Supply exactly one full local sha256 image ID for the Node worker")
    args.remove(selectors[0])
    return image


def launch(args):
    host = os.environ.get("DOCKER_HOST", "")
    binary = shutil.which("docker")
    if not binary or not host.startswith("unix:///") or not Path(host[7:]).is_socket():
        raise SystemExit("A local Unix DOCKER_HOST and Docker CLI are required")
    reserved = {"codebuild-worker-fd", "codebuild-child-worker-fd"}
    if not args or any(x.lstrip("-").split("=")[0] in reserved for x in args):
        raise SystemExit("Supply the simulator executable and its local route flags")
    image = worker_image(args)
    nested = "--codebuild-nested" in args[1:]
    if nested:
        args = [args[0], *(arg for arg in args[1:] if arg != "--codebuild-nested")]
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as sockets:
        clean = {"PATH": "/usr/bin:/bin", "HOME": tmp}
        docker = [binary, "--config", tmp, "--host", host]
        profile = subprocess.run(
            [*docker, "image", "inspect", "--format",
             '{{.Id}} {{.Os}} {{if index .Config "Volumes"}}volumes{{else}}none{{end}}', image],
            env=clean, timeout=5, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
        )
        fields = profile.stdout.split()
        if (profile.returncode or len(fields) != 3 or fields[1:] != ["linux", "none"] or
                (image != IMAGE and fields[0] != image)):
            raise SystemExit("Preload the exact local Linux Node 24 image without declared volumes")
        channels, inherited, command = [], [], list(args)
        flags = ["--codebuild-worker-fd"]
        if nested:
            flags.append("--codebuild-child-worker-fd")
        for flag in flags:
            local, peer = socket.socketpair()
            channels.append(sockets.enter_context(local))
            inherited.append(sockets.enter_context(peer))
            command.extend([flag, str(peer.fileno())])
        with subprocess.Popen(command, env=clean, pass_fds=tuple(s.fileno() for s in inherited)) as simulator:
            for peer in inherited:
                peer.close()

            def stop(*_):
                simulator.terminate()

            signal.signal(signal.SIGINT, stop)
            signal.signal(signal.SIGTERM, stop)
            # A synchronous SDK call waits for the child on an independent
            # channel. Both jobs retain the same network and runtime limits.
            thread = None
            if nested:
                thread = threading.Thread(target=serve_worker, args=(channels[1], docker, clean, image))
                thread.start()
            try:
                serve_worker(channels[0], docker, clean, image)
            finally:
                stop()
                try:
                    simulator.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    simulator.kill()
                    simulator.wait()
                if thread:
                    thread.join()
            return simulator.wait()


if __name__ == "__main__":
    sys.exit(launch(sys.argv[1:]))
