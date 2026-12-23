"""Start the built simulator once and ask for its health.

Starting composes every provider. The AWS catalog binds each service
specification to its embedded official model and refuses an operation that is
neither served nor refused by name, an unknown member, a resource without an
identity and a duplicate. A mistake in a specification therefore stops the
binary here, and no test has to repeat the rules for a new service.
"""
import json
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path


def healthy(process, port, token):
    """Ask for the health for up to 30 seconds, while the process lives."""
    began = time.monotonic()
    while process.poll() is None and time.monotonic() - began < 30:
        try:
            request = urllib.request.Request('http://127.0.0.1:%d/_simulator/health' % port)
            request.add_header('X-Simulator-Token', token.read_text().strip())
            with urllib.request.urlopen(request, timeout=5) as response:
                if json.load(response)['status'] == 'ok' and process.poll() is None:
                    print('The simulator started in %.1f seconds.' % (time.monotonic() - began))
                    return True
        except OSError:  # Not listening yet, or no token file yet.
            time.sleep(0.1)
    return False


def main(binary):
    with tempfile.TemporaryDirectory(prefix='simulator-starts-') as directory:
        token, log = Path(directory, 'token'), Path(directory, 'log')
        for port in range(45660, 45670):
            with open(log, 'w') as output:
                process = subprocess.Popen([str(Path(binary).resolve()), '--listen', '127.0.0.1:%d' % port,
                                            '--token-file', str(token)], stdout=output, stderr=output)
                try:
                    started = healthy(process, port, token)
                    process.terminate()
                    process.wait(timeout=30)
                finally:
                    process.kill()  # Does nothing once the process has ended.
                    process.wait()
            if started:
                return 0
            text = log.read_text()
            if 'address already in use' not in text:
                print(text[-4000:], file=sys.stderr)
                return 1
    print('No free port for the start check.', file=sys.stderr)
    return 1


if __name__ == '__main__':
    sys.exit(main(sys.argv[1]))
