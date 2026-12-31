#!/usr/bin/env python3
"""Pinned community SDK against two owned standalone processes; no cloud access."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import tempfile

from sakura_cli import BASE, CLI, create, frame


def directories(cli, participant):
    """Public reference data still uses the configured owner's zone and authority."""
    root = BASE.removesuffix('/disk')
    caps = cli.call('GET', '/_simulator/v1/capabilities', token=participant)['sakuraDirectory']
    names = ('region', 'zone', 'product/disk', 'product/server')
    assert caps['endpoint'] == root and not caps['availabilityReported']
    assert caps['operations'] == sorted('GET /' + name + suffix for name in names for suffix in ('', '/{id}'))
    other = cli.call('POST', '/_simulator/v1/access', {'Principal': 'other'})['AccessToken']
    before = frame(cli.db)
    zone = cli.call('GET', root + '/zone/31001', token=participant)['Zone']
    assert zone['Name'] == 'is1a' and zone['Region']['ID'] == '310'
    assert cli.call('GET', root + '/region/310', token=participant)['Region'] == zone['Region']
    cli.call('GET', root + '/product/disk', status=403, token=other, principal='other')
    cli.call('GET', root.replace('/is1a/', '/tk1a/') + '/zone', status=404, token=participant)
    cli.call('DELETE', root + '/product/server/1', status=405, token=participant)
    assert frame(cli.db) == before, 'directory reads or refusals changed the team database'


def network(binary, client, owned, directory):
    """Switches, interfaces and the resources beside them, across a restart of the process."""
    for phase in ('create', 'restarted'):
        cli = CLI(binary, directory, 'sdk-network')
        owned.append(cli)
        participant = cli.call('POST', '/_simulator/v1/access', {'Principal': 'learner'})['AccessToken']
        other = cli.call('POST', '/_simulator/v1/access', {'Principal': 'other'})['AccessToken']
        before = frame(cli.db)
        switches = BASE.removesuffix('disk') + 'switch'
        cli.call('GET', switches, status=403, token=other, principal='other')
        cli.call('POST', switches, {'Switch': {'Name': 'x'}}, status=403, token=other, principal='other')
        cli.call('POST', switches, {'Switch': {'Name': 'x'}}, status=401, token='')
        assert frame(cli.db) == before, 'a refused caller changed the saved state'
        completed = subprocess.run(
            [client], input=json.dumps({'Origin': cli.origin, 'Token': participant, 'Network': phase}),
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=45,
            env={'PATH': '/usr/bin:/bin', 'CI': '1'})
        assert completed.returncode == 0, 'SDK network client failed; output redacted'
        assert completed.stdout == f'Sakura SDK: network {phase} passed\n'
        cli.close()


def run(binary, client, report, server_metadata=False):
    owned = []
    with tempfile.TemporaryDirectory(prefix='sakura-sdk-') as directory:
        root = Path(directory)
        try:
            for label in ('a', 'b'):
                cli = CLI(binary, root / label, 'sdk-team-' + label)
                owned.append(cli)
                assert create(cli, 'sentinel') == '1'
            a, b = owned
            assert a.process.pid != b.process.pid and a.token != b.token
            for cli, peer in ((a, b), (b, a)):
                before = frame(peer.db)
                participant = cli.call('POST', '/_simulator/v1/access',
                                       {'Principal': 'learner'})['AccessToken']
                directories(cli, participant)
                completed = subprocess.run(
                    [client], input=json.dumps({'Origin': cli.origin, 'Token': participant}),
                    text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=45,
                    env={'PATH': '/usr/bin:/bin', 'CI': '1'})
                assert completed.returncode == 0, 'SDK client failed; output redacted'
                assert completed.stdout == 'Sakura SDK: 9 real Disk calls passed\n'
                assert not completed.stderr
                assert frame(peer.db) == before, 'peer SQLite changed'
                if server_metadata:
                    server_run = subprocess.run(
                        [client], input=json.dumps({'Origin': cli.origin, 'Token': participant,
                                                    'ServerMetadata': True}),
                        text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=45,
                        env={'PATH': '/usr/bin:/bin', 'CI': '1'})
                    assert server_run.returncode == 0, 'SDK Server client failed; output redacted'
                    assert server_run.stdout == 'Sakura SDK: 8 real Server metadata calls passed\n'
                    assert not server_run.stderr
                    assert frame(peer.db) == before, 'peer SQLite changed during Server metadata'

                disks = cli.call('GET', BASE)['Disks']
                assert len(disks) == 1 and disks[0]['ID'] == '1'
                assert disks[0]['Name'] == 'sentinel'
                cli.call('DELETE', BASE + '/1')
                assert cli.call('GET', BASE)['Disks'] == []
            peers = [frame(cli.db) for cli in (a, b)]
            network(binary, client, owned, root / 'network')
            assert peers == [frame(cli.db) for cli in (a, b)], 'another team changed'
        finally:
            cleanup_failures = 0
            for cli in reversed(owned):
                try:
                    cli.close()
                except BaseException:
                    # A reader/leak failure or interrupt from close must not
                    # skip another close attempt. Never expose raw errors.
                    cleanup_failures += 1
            if cleanup_failures:
                raise AssertionError(
                    '%s owned CLI cleanup checks failed; details redacted' % cleanup_failures
                ) from None
    result = {
        'success': True,
        'binarySHA256': hashlib.sha256(Path(binary).read_bytes()).hexdigest(),
        'sdkCommit': 'd8e98d8762e049e3ffd40bc70667cf9ad20029c0',
        'sdkCallsPerProcess': 9,
        'processes': 2,
        'checks': ['real SDK serializer and decoder', 'five Disk operations',
                   'JSON pagination', 'neutral Icon', '400 and 404 SDK errors',
                   'description clear', 'participant credentials',
                   'peer SQLite preservation', 'native cleanup',
                   'region, zone and local disk and server plan list and detail',
                   'directory owner, zone, unchanged database and read-only methods',
                   'switch, interface, packet filter, bridge, note, icon, SSH key and disk connection',
                   'network state after a restart'],
        'unverified': ['stock SDK authentication/endpoint/retry/waiter behavior',
                       'real cloud equivalence', 'VM or block I/O'],
    }
    if server_metadata:
        result['serverMetadataSDKCallsPerProcess'] = 8
        result['checks'] += ['five Server metadata operations', 'persisted metadata update',
                             'deleted Server 404', 'Server list empty after cleanup']
    Path(report).write_text(json.dumps(result, indent=2) + '\n')
    calls = 34 if server_metadata else 18
    print(f'Sakura SDK acceptance passed: two standalone processes, {calls} SDK calls')


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', required=True)
    parser.add_argument('--client', required=True)
    parser.add_argument('--report', required=True)
    parser.add_argument('--server-metadata', action='store_true')
    args = parser.parse_args()
    run(str(Path(args.binary).resolve(strict=True)),
        str(Path(args.client).resolve(strict=True)), args.report, args.server_metadata)
