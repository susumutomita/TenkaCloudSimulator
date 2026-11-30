#!/usr/bin/env python3
"""Two opt-in real-node inventory probes; original full Battle is not graded."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time


def write(path, value):
    temporary = path.with_suffix('.next')
    with temporary.open('x') as stream:
        json.dump(value, stream, indent=2, sort_keys=True)
        stream.write('\n')
    temporary.replace(path)


def validated(work):
    rehearsal = json.loads((work / 'report.json').read_text())
    inventory = json.loads((work / 'inventory-report.json').read_text())
    assert rehearsal['result'] == 'PARTIAL' and 'failure' not in rehearsal
    phases = {phase['name']: phase for phase in rehearsal['phases']}
    assert {'startup', 'initialize', 'shutdown'} <= phases.keys()
    checks = {check['name']: check for phase in rehearsal['phases'] for check in phase['checks']}
    assert checks and all(check['passed'] is True for check in checks.values())
    required = {'simulator-ready-with-pinned-bundle', 'battle-runtime-configured', 'no-vm-before-deployment',
                'stack-create-complete', 'one-real-qemu-guest-process',
                'ec2-readback-matches-completed-stack-instance', 'simulator-exit-and-no-guest-left'}
    assert required <= checks.keys()
    assert checks['simulator-exit-and-no-guest-left']['exitCode'] == 0
    assert inventory['result'] == 'PASS'
    for key in ('actualSDK', 'twoHeldNodes', 'realPagination', 'wrongRoleDenied', 'wrongActionDenied',
                'wrongResourceDenied', 'wrongRegionDenied', 'otherNodeDenied', 'replaced', 'cleared',
                'populatedPeerPreserved', 'ownedStackAndGuestCleanup', 'inventoryRoleCleanup',
                'retirementInventoryWritten', 'inventoryRowsRemoved'):
        assert inventory[key] is True, key
    return {'team': inventory['team'], 'inventory': inventory,
            'initializedRehearsal': 'PARTIAL; intentionally stopped after initialize',
            'physicalShutdown': True, 'binarySha256': rehearsal['simulator']['binarySha256']}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', required=True)
    parser.add_argument('--bundle', required=True)
    parser.add_argument('--challenge-root', required=True)
    parser.add_argument('--work', required=True)
    parser.add_argument('--region', default='ap-northeast-1')
    parser.add_argument('--browser', action='store_true')
    parser.add_argument('--commands-and-sessions', action='store_true')
    parser.add_argument('--timeout', type=int, default=2400)
    args = parser.parse_args()
    assert 300 <= args.timeout <= 3600
    # Never clear a profile, credentials, or a connection binding to make a
    # nominally neutral runner pass. The original rehearsal owns its defaults.
    assert not any(key.startswith(('AWS_', 'BOTO_')) for key in os.environ)
    os.umask(0o077)
    work = Path(args.work).resolve()
    work.mkdir(mode=0o700, parents=False, exist_ok=False)
    coordination = work / 'coordination'
    coordination.mkdir(mode=0o700)
    binary = Path(args.binary).resolve(strict=True)
    bundle, challenge = Path(args.bundle).resolve(strict=True), Path(args.challenge_root).resolve(strict=True)
    source = Path(__file__).resolve().with_name('rehearsal.py')
    processes, outputs, reports = {}, {}, {}
    outcome = {'schemaVersion': 1, 'result': 'FAIL', 'scope': 'two real local managed-node inventory probes; no whole Battle grade',
               'binarySha256': hashlib.sha256(binary.read_bytes()).hexdigest()}
    deadline = time.monotonic() + args.timeout
    try:
        for team in ('a', 'b'):
            outputs[team] = (work / ('team-' + team + '.private.log')).open('x')
            command = [sys.executable, '-I', str(source), '--binary', str(binary), '--bundle', str(bundle),
                       '--challenge-root', str(challenge), '--work', str(work / ('team-' + team)),
                       '--region', args.region, '--stop-after', 'initialize',
                       '--ssm-inventory-coordination', str(coordination), '--ssm-inventory-team', team]
            if args.commands_and_sessions:
                command.append('--ssm-command-session-probe')
            if args.browser and team == 'a':
                command.append('--ssm-inventory-browser')
            processes[team] = subprocess.Popen(command, stdout=outputs[team], stderr=subprocess.STDOUT)
        observed = set()
        while len(observed) != 2:
            assert time.monotonic() < deadline, 'paired inventory physical acceptance deadline'
            for team, process in processes.items():
                status = process.poll()
                if status is None or team in observed:
                    continue
                observed.add(team)
                if status == 0:
                    reports[team] = validated(work / ('team-' + team))
                    write(coordination / (team + '-exited.json'), {'cleanPhysicalExit': True})
                else:
                    write(coordination / (team + '-failed.json'), {'errorType': 'ChildExit'})
                    raise AssertionError('a paired inventory child failed')
            time.sleep(.2)
        assert reports['a']['binarySha256'] == reports['b']['binarySha256'] == outcome['binarySha256']
        assert reports['b']['inventory']['preservedAfterPeerProcessExit'] is True
        if args.commands_and_sessions:
            assert all(reports[team]['inventory']['commandsAndSessionsCompleted'] is True for team in ('a', 'b'))
            assert reports['a']['inventory']['timeoutUnknownQualified'] is True
            assert reports['b']['inventory']['commandPreservedAfterPeerExit'] is True
        if args.browser:
            assert reports['a']['inventory']['browserInvoked'] is True and reports['a']['inventory']['browserCompleted'] is True
        outcome.update(result='PASS', teams=[reports['a'], reports['b']], twoProcesses=True,
                       peerDataAfterOtherPhysicalExit=True, physicalCleanup=True, browserRequested=args.browser,
                       commandsAndSessionsRequested=args.commands_and_sessions)
    except BaseException as error:
        outcome['failureType'] = type(error).__name__
        raise
    finally:
        original = sys.exception()
        cleanup_failed = False
        for team, process in processes.items():
            if process.poll() is None:
                marker = coordination / (team + '-failed.json')
                if not marker.exists():
                    write(marker, {'errorType': 'ParentStopping'})
                # SIGINT reaches Python's protected exception/finally path;
                # SIGTERM would bypass the rehearsal's actual VM cleanup.
                process.send_signal(signal.SIGINT)
        for process in processes.values():
            try:
                process.wait(timeout=90)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=10)
                cleanup_failed = True
        for output in outputs.values():
            output.close()
        if cleanup_failed:
            outcome['result'] = 'FAIL'
            outcome['forcedChildTermination'] = True
        write(work / 'inventory-pair-report.json', outcome)
        if cleanup_failed:
            if original is not None:
                original.add_note('A paired rehearsal required forced termination; cleanup is unqualified.')
            else:
                raise AssertionError('paired physical cleanup did not qualify')
    print(json.dumps({'result': outcome['result'], 'twoProcesses': outcome['twoProcesses'],
                      'peerDataAfterOtherPhysicalExit': outcome['peerDataAfterOtherPhysicalExit'],
                      'physicalCleanup': outcome['physicalCleanup'], 'browserRequested': args.browser,
                      'commandsAndSessionsRequested': args.commands_and_sessions}, sort_keys=True))


if __name__ == '__main__':
    main()
