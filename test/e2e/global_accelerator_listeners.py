"""Drive Global Accelerator listeners and endpoint groups with boto3 against the built simulator.

Creates a disabled standard accelerator, two listeners and endpoint groups in
two Regions, adds and removes endpoints, refuses overlapping ports, quotas and
deletes out of order, asks for a local route selection, restarts the process
and cleans up. No AWS account or network is used; the SDK is held to the
loopback origin. The load balancer ARN names nothing here, so it stays INITIAL.
"""
import json
import tempfile
import urllib.parse
import urllib.request

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def route(team, listener, port, nearest, client):
    query = urllib.parse.urlencode({'listener': listener, 'client': client, 'port': port, 'nearest': nearest})
    request = urllib.request.Request(f'{team.endpoint}/_globalaccelerator/route?{query}', headers={
        'X-Simulator-Token': team.token, 'X-Simulator-Service': 'globalaccelerator', 'X-Simulator-Region': 'us-west-2'})
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.load(response)


def main():
    alb = 'arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/web/0123456789abcdef'
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            ga = team.client('globalaccelerator')
            acc = ga.create_accelerator(Name='edge', Enabled=False, IdempotencyToken='acc')['Accelerator']['AcceleratorArn']
            web = ga.create_listener(AcceleratorArn=acc, PortRanges=[{'FromPort': 80, 'ToPort': 80}, {'FromPort': 443, 'ToPort': 443}],
                                     Protocol='TCP', IdempotencyToken='web')['Listener']
            assert web['ClientAffinity'] == 'NONE' and web['ListenerArn'].startswith(acc + '/listener/')
            # Ports are unique for the accelerator, whatever the protocol.
            refused(lambda: ga.create_listener(AcceleratorArn=acc, PortRanges=[{'FromPort': 443, 'ToPort': 450}], Protocol='UDP', IdempotencyToken='dup'),
                    'InvalidPortRangeException')
            # Every Global Accelerator operation runs in us-west-2 only; another Region is refused.
            east = team.client('globalaccelerator', region='us-east-1')
            refused(lambda: east.list_listeners(AcceleratorArn=acc), 'InvalidArgumentException')
            game = ga.create_listener(AcceleratorArn=acc, PortRanges=[{'FromPort': 7000, 'ToPort': 7010}], Protocol='UDP',
                                      ClientAffinity='SOURCE_IP', IdempotencyToken='game')['Listener']['ListenerArn']
            tokyo = ga.create_endpoint_group(ListenerArn=web['ListenerArn'], EndpointGroupRegion='ap-northeast-1', IdempotencyToken='tokyo',
                                             EndpointConfigurations=[{'EndpointId': alb}], TrafficDialPercentage=50,
                                             PortOverrides=[{'ListenerPort': 443, 'EndpointPort': 8443}])['EndpointGroup']
            assert tokyo['HealthCheckPort'] == 80 and tokyo['HealthCheckProtocol'] == 'TCP' and tokyo['ThresholdCount'] == 3
            [endpoint] = tokyo['EndpointDescriptions']
            assert endpoint == {'EndpointId': alb, 'Weight': 128, 'HealthState': 'INITIAL', 'ClientIPPreservationEnabled': True}, endpoint
            refused(lambda: ga.create_endpoint_group(ListenerArn=web['ListenerArn'], EndpointGroupRegion='ap-northeast-1', IdempotencyToken='again'),
                    'EndpointGroupAlreadyExistsException')
            # An endpoint port of a port override cannot fall in a listener port range.
            refused(lambda: ga.update_listener(ListenerArn=game, PortRanges=[{'FromPort': 8000, 'ToPort': 9000}]), 'InvalidPortRangeException')
            virginia = ga.create_endpoint_group(ListenerArn=web['ListenerArn'], EndpointGroupRegion='us-east-1', IdempotencyToken='virginia',
                                                HealthCheckProtocol='HTTP', HealthCheckIntervalSeconds=10)['EndpointGroup']
            assert virginia['HealthCheckPath'] == '/'
            group = virginia['EndpointGroupArn']
            instances = [{'EndpointId': f'i-0123456789abcde{i:02x}', 'Weight': i} for i in range(10)]
            added = ga.add_endpoints(EndpointGroupArn=group, EndpointConfigurations=instances)
            assert len(added['EndpointDescriptions']) == 10
            refused(lambda: ga.add_endpoints(EndpointGroupArn=group, EndpointConfigurations=[{'EndpointId': 'eipalloc-0123456789abcdef0'}]),
                    'LimitExceededException')
            ga.remove_endpoints(EndpointGroupArn=group, EndpointIdentifiers=[{'EndpointId': instances[0]['EndpointId']}])
            # The dial of 50 percent keeps half of the nearest Region's connections; weight 0 was removed above.
            asked = [route(team, web['ListenerArn'], 443, 'ap-northeast-1,us-east-1', f'203.0.113.{i}:50000') for i in range(1, 101)]
            near = [r for r in asked if r['endpointGroupRegion'] == 'ap-northeast-1']
            assert 25 < len(near) < 75 and {(r['endpointId'], r['endpointPort']) for r in near} == {(alb, 8443)}, len(near)
            assert all(r['selection'] == 'WEIGHT' and r['healthState'] == 'INITIAL' and not r['trafficMoved'] for r in asked)
            assert route(team, web['ListenerArn'], 443, 'ap-northeast-1,us-east-1', '203.0.113.1:50000') == asked[0]
            groups = []
            token = None
            while True:
                page = ga.list_endpoint_groups(ListenerArn=web['ListenerArn'], MaxResults=1, **({'NextToken': token} if token else {}))
                groups += [g['EndpointGroupRegion'] for g in page['EndpointGroups']]
                token = page.get('NextToken')
                if not token:
                    break
            assert groups == ['ap-northeast-1', 'us-east-1'], groups
            refused(lambda: ga.delete_listener(ListenerArn=web['ListenerArn']), 'AssociatedEndpointGroupFoundException')
            refused(lambda: ga.delete_accelerator(AcceleratorArn=acc), 'AssociatedListenerFoundException')

            team.stop()
            team.start()
            ga = team.client('globalaccelerator')
            after = ga.describe_endpoint_group(EndpointGroupArn=group)['EndpointGroup']
            assert len(after['EndpointDescriptions']) == 9 and after['HealthCheckIntervalSeconds'] == 10
            assert [l['ListenerArn'] for l in ga.list_listeners(AcceleratorArn=acc)['Listeners']] == [web['ListenerArn'], game]
            assert ga.describe_endpoint_group(EndpointGroupArn=tokyo['EndpointGroupArn'])['EndpointGroup']['PortOverrides'] == [
                {'ListenerPort': 443, 'EndpointPort': 8443}]

            for arn in (tokyo['EndpointGroupArn'], group):
                ga.delete_endpoint_group(EndpointGroupArn=arn)
            for arn in (web['ListenerArn'], game):
                ga.delete_listener(ListenerArn=arn)
            ga.delete_accelerator(AcceleratorArn=acc)
            assert not ga.list_accelerators()['Accelerators']
        finally:
            team.stop()
    print('Listeners, endpoint groups, endpoints, refusals, paging, restart and cleanup passed.')


if __name__ == '__main__':
    main()
