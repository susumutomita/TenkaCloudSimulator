"""Drive the CodeGuru Profiler agent data path through the built binary with boto3.

An agent reads its configuration, posts JSON profiles in the format of the AWS
CodeGuru Profiler Python agent, and a caller lists and reads the aggregated
profiles. The script restarts the binary and checks that the aggregates, the
profile token and the profiling status survive, that another Region and
another team see nothing, and that deleting the group removes its data.
No AWS account, credentials or network are used.
"""
from datetime import datetime, timedelta, timezone
import json
import tempfile

from aws_catalog import Team, refused


def profile(stacks):
    """Build a profile as the Python agent's ProfileEncoder writes it."""
    root = {}
    for path, count in stacks.items():
        node = root
        for frame in path.split('/'):
            node = node.setdefault('children', {}).setdefault(frame, {})
        node['counts'] = {'WALL_TIME': count}
    return json.dumps({
        'start': 1793966400000, 'end': 1793966700000,
        'agentMetadata': {'sampleWeights': {'WALL_TIME': 1.0}, 'durationInMs': 300000,
                          'agentInfo': {'type': 'PythonAgent', 'version': '1.2.4'}, 'numTimesSampled': 3},
        'callgraph': root, 'debugInfo': {},
    })


def count(graph, path):
    node = graph
    for frame in path.split('/'):
        node = node.get('children', {}).get(frame)
        if node is None:
            return None
    return node.get('counts', {}).get('WALL_TIME')


def aggregated(client, **window):
    reply = client.get_profile(profilingGroupName='e2e-service', accept='application/json', **window)
    assert reply['contentType'] == 'application/json', reply['contentType']
    return json.loads(reply['profile'].read())


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = team.client('codeguruprofiler')
            sdk.create_profiling_group(profilingGroupName='e2e-service')
            configuration = sdk.configure_agent(profilingGroupName='e2e-service', fleetInstanceId='i-0e2e')['configuration']
            assert configuration == {'shouldProfile': True, 'periodInSeconds': 300}, configuration
            sdk.post_agent_profile(profilingGroupName='e2e-service', contentType='application/json',
                                   agentProfile=profile({'main/handler/query': 3, 'main/idle': 1}), profileToken='e2e-token')
            sdk.post_agent_profile(profilingGroupName='e2e-service', contentType='application/json',
                                   agentProfile=profile({'main/handler/query': 4}))
            # A retried post with the same token is not stored twice.
            sdk.post_agent_profile(profilingGroupName='e2e-service', contentType='application/json',
                                   agentProfile=profile({'main/handler/query': 3, 'main/idle': 1}), profileToken='e2e-token')
            refused('ValidationException', lambda: sdk.post_agent_profile(profilingGroupName='e2e-service',
                    contentType='application/x-amzn-ion', agentProfile=b'\xe0\x01\x00\xea'), 400)
            refused('ValidationException', lambda: sdk.get_profile(profilingGroupName='e2e-service', period='PT1H'), 400)
            refused('ResourceNotFoundException', lambda: sdk.post_agent_profile(profilingGroupName='e2e-missing',
                    contentType='application/json', agentProfile=profile({'a': 1})), 404)

            graph = aggregated(sdk, period='PT1H')['callgraph']
            assert count(graph, 'main/handler/query') == 7 and count(graph, 'main/idle') == 1, graph
            shallow = aggregated(sdk, period='PT1H', maxDepth=1)['callgraph']
            assert count(shallow, 'main') is None and count(shallow, 'main/handler') is None and 'main' in shallow['children'], shallow
            now = datetime.now(timezone.utc)
            window = {'startTime': now - timedelta(days=1), 'endTime': now + timedelta(hours=1)}
            pages = sdk.get_paginator('list_profile_times')
            for period in ('PT5M', 'PT1H', 'P1D'):
                times = [t['start'] for page in pages.paginate(profilingGroupName='e2e-service', period=period, PaginationConfig={'PageSize': 1}, **window) for t in page['profileTimes']]
                assert 1 <= len(times) <= 2, (period, times)
            status = sdk.describe_profiling_group(profilingGroupName='e2e-service')['profilingGroup']['profilingStatus']
            assert status['latestAgentOrchestratedAt'] and status['latestAgentProfileReportedAt'], status

            tokyo = team.client('codeguruprofiler', region='ap-northeast-1')
            refused('ResourceNotFoundException', lambda: tokyo.list_profile_times(profilingGroupName='e2e-service', period='PT5M', **window), 404)
            assert other.client('codeguruprofiler').list_profiling_groups()['profilingGroupNames'] == []

            team.stop()
            team.start()
            sdk = team.client('codeguruprofiler')
            graph = aggregated(sdk, period='PT1H')['callgraph']
            assert count(graph, 'main/handler/query') == 7, graph
            sdk.post_agent_profile(profilingGroupName='e2e-service', contentType='application/json',
                                   agentProfile=profile({'main/handler/query': 3, 'main/idle': 1}), profileToken='e2e-token')
            assert count(aggregated(sdk, period='PT1H')['callgraph'], 'main/handler/query') == 7
            assert sdk.describe_profiling_group(profilingGroupName='e2e-service')['profilingGroup']['profilingStatus']['latestAgentProfileReportedAt']

            sdk.update_profiling_group(profilingGroupName='e2e-service', agentOrchestrationConfig={'profilingEnabled': False})
            assert sdk.configure_agent(profilingGroupName='e2e-service')['configuration']['shouldProfile'] is False
            sdk.delete_profiling_group(profilingGroupName='e2e-service')
            sdk.create_profiling_group(profilingGroupName='e2e-service')
            assert aggregated(sdk, period='PT1H')['callgraph'] == {}
            sdk.delete_profiling_group(profilingGroupName='e2e-service')
            assert sdk.list_profiling_groups()['profilingGroupNames'] == []
        finally:
            team.stop()
            other.stop()
    print('CodeGuru Profiler agent configuration, profile posts with token replay, aggregation, paging, restart, Region and team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
