#!/usr/bin/env python3
"""Deploy the unchanged template of any exercise on a real guest without the Internet.

  exercise.py --binary SIMULATOR --bundle DIR --template FILE --work NEW_DIR
              --get [alb:]PORT/PATH [--get ...] [Parameter=Value ...]

The bundle comes from `build_bundle.py --exercise SCRIPT`, where SCRIPT is what
tools/stack-user-data prints for the stack name `exercise` and the same template and
parameters. A pass means: the stack was created, every --get answered 200 once, the
stack was deleted, no emulator was left and the simulator exited 0. A --get goes to
the published port of the instance, or with alb: in front to that listener of the
stack's load balancer.
It does not show that the start script ran to its end, so give a --get that only a
finished start answers. It does not play the exercise or score it.
WORK/report.json holds the result.
"""
import argparse
import hashlib
import http.client
import json
import os
import pathlib
import signal
import socket
import subprocess
import sys
import time

os.environ.update(AWS_CONFIG_FILE='/dev/null', AWS_SHARED_CREDENTIALS_FILE='/dev/null', AWS_EC2_METADATA_DISABLED='true')
import boto3  # noqa: E402
from botocore.config import Config  # noqa: E402
from botocore.exceptions import ClientError  # noqa: E402

REGION = 'ap-northeast-1'
STACK = 'exercise'  # The recording has to use this name too: tools/stack-user-data gets it as an argument.
HOURS = 2


def runtime_config(bundle, work):
    """The strict runtime file of docs/start.md for this bundle and this run."""
    manifest = (bundle / 'manifest.json').read_bytes()
    disk = next(entry for entry in json.loads(manifest)['files'] if entry['path'].endswith('.qcow2'))
    start = int(time.time() * 1000)
    end = start + HOURS * 3600 * 1000
    return {
        'bundleManifest': str(bundle / 'manifest.json'), 'bundleArchive': str(bundle / 'guest-bundle.tar.gz'),
        'manifestSha256': hashlib.sha256(manifest).hexdigest(), 'sessionImageSha256': disk['sha256'],
        'runtimeDirectory': str(work / 'rt'),
        'layout': {'emulator': 'bin/qemu-system-x86_64', 'firmware': 'firmware/bios-256k.bin', 'baseDisk': disk['path']},
        'imageIds': ['ami-0a1b2c3d4e5f60718'], 'lifetimeUntilMs': end,
        'clock': {'domain': 'exercise', 'validFromMs': start - 1000, 'validUntilMs': end},
    }


class Simulator:
    def __init__(self, binary, bundle, work):
        work.mkdir(mode=0o700, parents=True)
        (work / 'rt').mkdir(mode=0o700)
        config = work / 'runtime.json'
        config.touch(mode=0o600)
        config.write_text(json.dumps(runtime_config(bundle, work)))
        with socket.socket() as free:
            free.bind(('127.0.0.1', 0))
            self.port = free.getsockname()[1]
        self.work = work
        with open(work / 'simulator.log', 'w') as log:
            # An empty PATH: nothing but the bundle may be used.
            self.process = subprocess.Popen(
                [str(binary), '--listen', f'127.0.0.1:{self.port}', '--state', str(work / 'state.db'),
                 '--token-file', str(work / 'token'), '--battle-runtime-config', str(config)],
                cwd=work, env={'PATH': '/nonexistent'}, stdout=log, stderr=subprocess.STDOUT)

    def get(self, path, timeout=20):
        connection = http.client.HTTPConnection('127.0.0.1', self.port, timeout=timeout)
        try:
            connection.request('GET', path, headers={'X-Simulator-Token': (self.work / 'token').read_text().strip()})
            response = connection.getresponse()
            return response.status, response.read(4096).decode(errors='replace')
        except (OSError, http.client.HTTPException) as error:
            return 0, type(error).__name__
        finally:
            connection.close()

    def wait(self, path, seconds):
        """Asks until the answer is 200; returns the last answer."""
        end = time.monotonic() + seconds
        while True:
            answer = self.get(path)
            if answer[0] == 200 or self.process.poll() is not None or time.monotonic() > end:
                return answer
            time.sleep(3)

    def cloudformation(self):
        return boto3.client(
            'cloudformation', region_name=REGION, endpoint_url=f'http://127.0.0.1:{self.port}',
            aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=(self.work / 'token').read_text().strip(),
            config=Config(read_timeout=1800, retries={'max_attempts': 0}, proxies={}))

    def emulators(self):
        """Processes that run from the bundle that this simulator unpacked."""
        listing = subprocess.run(['ps', '-A', '-ww', '-o', 'command='], capture_output=True, text=True, check=True).stdout
        # Not the supervisor of macOS, which has the same words after its own name.
        programs = [line.split(' ', 1)[0] for line in listing.splitlines()]
        return sum(str(self.work / 'rt') in program and 'qemu-system' in program for program in programs)

    def stop(self):
        self.process.terminate()
        try:
            return self.process.wait(timeout=120)
        except subprocess.TimeoutExpired:
            self.process.kill()
            return self.process.wait()


def settled(cloudformation, seconds):
    """The status of the stack once nothing is in progress, or GONE."""
    end = time.monotonic() + seconds
    while True:
        try:
            status = cloudformation.describe_stacks(StackName=STACK)['Stacks'][0]['StackStatus']
        except ClientError as error:
            if error.response['Error'].get('Message') != 'Stack does not exist.':
                raise
            return 'GONE'
        if not status.endswith('_IN_PROGRESS') or time.monotonic() > end:
            return status
        time.sleep(1)


def play(simulator, args, report):
    def note(name, value):
        report[name] = value
        print(f'[exercise {time.strftime("%H:%M:%S")}] {name}: {json.dumps(value)}', flush=True)

    status, _ = simulator.wait('/_simulator/health', 60)
    if status != 200:
        raise SystemExit(f'the simulator did not start; see {simulator.work / "simulator.log"}')
    cloudformation = simulator.cloudformation()
    started = time.monotonic()
    cloudformation.create_stack(
        StackName=STACK, TemplateBody=args.template.read_text(), Capabilities=['CAPABILITY_NAMED_IAM'],
        Parameters=[dict(zip(('ParameterKey', 'ParameterValue'), value.split('=', 1))) for value in args.parameters])
    try:
        note('stack', settled(cloudformation, 600))
        created = [event for page in cloudformation.get_paginator('describe_stack_events').paginate(StackName=STACK)
                   for event in page['StackEvents'] if event['ResourceStatus'] == 'CREATE_COMPLETE']
        instances, balancers = (sorted({event['PhysicalResourceId'] for event in created if event['ResourceType'] == kind})
                                for kind in ('AWS::EC2::Instance', 'AWS::ElasticLoadBalancingV2::LoadBalancer'))
        note('instances', instances)
        note('emulatorsWhileRunning', simulator.emulators())
        instance, = instances
        answers = {}
        for wanted in args.get:
            port, _, path = wanted.removeprefix('alb:').partition('/')
            host = f'_ec2/{REGION}/{instance}'
            if wanted.startswith('alb:'):
                balancer, = balancers  # arn:…:loadbalancer/app/NAME/ID
                host = f'_elb/{REGION}/{balancer.split("/")[2]}'
            left = args.minutes * 60 - (time.monotonic() - started)
            answers[wanted] = simulator.wait(f'/_simulator/providers/aws/{host}/{port}/{path}', max(left, 0))
            note(f'GET {wanted}', answers[wanted])
        note('seconds', round(time.monotonic() - started))
    finally:
        cloudformation.delete_stack(StackName=STACK)
        note('stackAfterDelete', settled(cloudformation, 600))
        note('emulatorsAfterDelete', simulator.emulators())
    return (report['stack'] == 'CREATE_COMPLETE' and report['stackAfterDelete'] in ('GONE', 'DELETE_COMPLETE')
            and report['emulatorsWhileRunning'] == 1 and report['emulatorsAfterDelete'] == 0
            and all(status == 200 for status, _ in answers.values()))


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--binary', type=lambda path: pathlib.Path(path).resolve(), required=True)
    parser.add_argument('--bundle', type=lambda path: pathlib.Path(path).resolve(), required=True)
    parser.add_argument('--template', type=pathlib.Path, required=True)
    parser.add_argument('--work', type=lambda path: pathlib.Path(path).resolve(), required=True, help='new directory with a short path')
    parser.add_argument('--get', action='append', required=True, metavar='[alb:]PORT/PATH')
    parser.add_argument('--minutes', type=float, default=40, help='until every --get must have answered (default: 40)')
    parser.add_argument('parameters', nargs='*', metavar='Parameter=Value')
    args = parser.parse_args()
    if not 0 < args.minutes <= HOURS * 60 - 20:
        parser.error(f'--minutes must leave 20 of the {HOURS * 60} minutes that a guest may run')
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))  # so that the simulator is stopped too
    report = {'binarySha256': hashlib.sha256(args.binary.read_bytes()).hexdigest(),
              'templateSha256': hashlib.sha256(args.template.read_bytes()).hexdigest(),
              'manifestSha256': hashlib.sha256((args.bundle / 'manifest.json').read_bytes()).hexdigest()}
    simulator = Simulator(args.binary, args.bundle, args.work)
    passed = False
    try:
        passed = play(simulator, args, report)
    finally:
        report['exitCode'] = simulator.stop()
        report['passed'] = passed = passed and report['exitCode'] == 0
        (args.work / 'report.json').write_text(json.dumps(report, indent=1) + '\n')
    print('PASSED' if passed else 'FAILED')
    return 0 if passed else 1


if __name__ == '__main__':
    sys.exit(main())
