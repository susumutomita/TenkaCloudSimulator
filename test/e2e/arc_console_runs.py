"""Drive the ARC routing control workflow across two teams, a denied participant,
a dropped connection, the Cloudscape console and the Scalar API reference.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/arc_console_runs.py
"""
import json
import os
import re
import socket
import tempfile
import urllib.error
import urllib.request
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from aws_catalog import Team

TARGET = 'ToggleCustomerAPI.'


def build(config, name):
    cluster = config.create_cluster(ClusterName=name)['Cluster']['ClusterArn']
    panel = config.create_control_panel(ClusterArn=cluster, ControlPanelName='app')['ControlPanel']['ControlPanelArn']
    east = config.create_routing_control(ClusterArn=cluster, ControlPanelArn=panel, RoutingControlName='east')['RoutingControl']['RoutingControlArn']
    west = config.create_routing_control(ClusterArn=cluster, ControlPanelArn=panel, RoutingControlName='west')['RoutingControl']['RoutingControlArn']
    rule = config.create_safety_rule(AssertionRule={'ControlPanelArn': panel, 'Name': 'one-on', 'AssertedControls': [east, west],
        'RuleConfig': {'Type': 'ATLEAST', 'Threshold': 1, 'Inverted': False}, 'WaitPeriodMs': 0})['AssertionRule']['SafetyRuleArn']
    return cluster, panel, east, west, rule


def denied(call):
    try:
        call()
    except ClientError as error:
        return error.response
    raise AssertionError('call was not refused')


def dropped_update(team, arn):
    """Send an UpdateRoutingControlState whose body never completes, then close the socket."""
    body = json.dumps({'RoutingControlArn': arn, 'RoutingControlState': 'On'}).encode()
    head = (f'POST / HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\nX-Simulator-Token: {team.token}\r\n'
            f'X-Amz-Target: {TARGET}UpdateRoutingControlState\r\nContent-Type: application/x-amz-json-1.0\r\n'
            'Authorization: AWS4-HMAC-SHA256 Credential=TCSIMCATALOG/20261211/us-east-1/route53-recovery-cluster/aws4_request, SignedHeaders=host, Signature=0\r\n'
            f'Content-Length: {len(body)}\r\n\r\n').encode()
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as conn:
        conn.sendall(head + body[: len(body) // 2])
    # The closed connection must not apply the half-sent change.


def main():
    from playwright.sync_api import expect, sync_playwright
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir, sync_playwright() as pw:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            config, data = a.client('route53-recovery-control-config'), a.client('route53-recovery-cluster')
            cluster, panel, east, west, rule = build(config, 'team-a')
            data.update_routing_control_state(RoutingControlArn=east, RoutingControlState='On')

            # Two teams: separate processes, databases and tokens.
            assert b.client('route53-recovery-control-config').list_clusters()['Clusters'] == []
            assert b.client('route53-recovery-cluster').list_routing_controls()['RoutingControls'] == []
            foreign = denied(lambda: b.client('route53-recovery-cluster').get_routing_control_state(RoutingControlArn=east))
            assert foreign['Error']['Code'] == 'ResourceNotFoundException', foreign
            request = urllib.request.Request(a.endpoint + '/_simulator/health', headers={'X-Simulator-Token': b.token})
            try:
                urllib.request.urlopen(request, timeout=5)
                raise AssertionError("team B's token was accepted by team A")
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code

            # A participant allowed to read but not to change states.
            a.control('PUT', '/_simulator/v1/iam/principals/viewer/policy', {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow',
                'Action': ['route53-recovery-cluster:GetRoutingControlState', 'route53-recovery-cluster:ListRoutingControls'], 'Resource': '*'}]})
            viewer = a.client('route53-recovery-cluster', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'viewer'})['AccessToken'])
            assert viewer.get_routing_control_state(RoutingControlArn=west)['RoutingControlState'] == 'Off'
            refusal = denied(lambda: viewer.update_routing_control_state(RoutingControlArn=west, RoutingControlState='On'))
            assert refusal['Error']['Code'] == 'AccessDeniedException' and refusal['ResponseMetadata']['HTTPStatusCode'] == 400, refusal
            assert data.get_routing_control_state(RoutingControlArn=west)['RoutingControlState'] == 'Off'

            # A client that disconnects in the middle of its request changes nothing.
            dropped_update(a, west)
            assert data.get_routing_control_state(RoutingControlArn=west)['RoutingControlState'] == 'Off'
            assert data.update_routing_control_state(RoutingControlArn=west, RoutingControlState='Off')['ResponseMetadata']['HTTPStatusCode'] == 200

            with pw.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(a.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(a.endpoint + '/_simulator/login', form={'token': a.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(a.endpoint + '/_simulator/console/#/catalog')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Application Recovery Controller - Recovery Cluster')).click()
                assert not errors, errors
                page.get_by_label('Control panel ARN').fill(panel)
                page.get_by_role('button', name='List routing controls', exact=True).click()
                east_row = page.get_by_role('row', name=re.compile('east'))
                expect(east_row.get_by_text('On', exact=True)).to_be_visible()
                # Turning east Off would leave no control On: the assertion rule refuses it in the console too.
                east_row.get_by_role('button', name='Set Off', exact=True).click()
                expect(page.get_by_text(re.compile(re.escape(rule)))).to_be_visible()
                assert data.get_routing_control_state(RoutingControlArn=east)['RoutingControlState'] == 'On'
                page.get_by_role('row', name=re.compile('west')).get_by_role('button', name='Set On', exact=True).click()
                expect(page.get_by_role('row', name=re.compile('west')).get_by_text('On', exact=True)).to_be_visible()
                assert data.get_routing_control_state(RoutingControlArn=west)['RoutingControlState'] == 'On'
                page.set_viewport_size({'width': 390, 'height': 844})
                expect(page.get_by_role('row', name=re.compile('east'))).to_be_visible()
                assert page.locator('html').evaluate('el => el.scrollWidth <= window.innerWidth + 1')
                page.set_viewport_size({'width': 1440, 'height': 960})

                # The same state through the Scalar API reference's Send button.
                docs = ctx.new_page()
                docs.on('pageerror', lambda error: errors.append(str(error)))
                docs.goto(a.endpoint + '/_simulator/docs/catalog.html?api=route53-recovery-cluster')
                docs.get_by_role('link', name='post /', exact=True).click()
                docs.get_by_test_id('example-picker').click()
                docs.get_by_role('option', name=TARGET.join(['X-Amz-Target: ', 'ListRoutingControls']), exact=True).click()
                docs.get_by_role('button', name='Test Request (post /)', exact=True).click()
                dialog = docs.get_by_role('dialog').filter(has=docs.get_by_role('button', name='Close Client', exact=True))
                req = dialog.get_by_role('region', name=re.compile('^Request: '))
                req.get_by_role('tab', name='Headers', exact=True).press('Enter')
                target_row = req.get_by_role('row', name=re.compile('^Include X-Amz-Target in request'))
                target_row.get_by_role('button', name=re.compile(r'^ToggleCustomerAPI\.')).click()
                docs.get_by_role('menuitem', name=TARGET + 'ListRoutingControls', exact=True).click()
                with docs.expect_response(lambda r: r.request.headers.get('x-amz-target') == TARGET + 'ListRoutingControls') as sent:
                    dialog.get_by_role('button', name=re.compile('^Send post request to ')).click()
                response = sent.value
                assert response.ok, response.status
                via_scalar = {c['RoutingControlArn']: c['RoutingControlState'] for c in response.json()['RoutingControls']}
                via_sdk = {c['RoutingControlArn']: c['RoutingControlState'] for c in data.list_routing_controls()['RoutingControls']}
                assert via_scalar == via_sdk and via_scalar[east] == 'On' and via_scalar[west] == 'On', (via_scalar, via_sdk)
                assert not outside and not errors, (outside, errors)
                ctx.close()

            a.stop()
            a.start()
            data = a.client('route53-recovery-cluster')
            assert data.get_routing_control_state(RoutingControlArn=west)['RoutingControlState'] == 'On'
            config = a.client('route53-recovery-control-config')
            config.delete_safety_rule(SafetyRuleArn=rule)
            for arn in (east, west):
                config.delete_routing_control(RoutingControlArn=arn)
            config.delete_control_panel(ControlPanelArn=panel)
            config.delete_cluster(ClusterArn=cluster)
            assert config.list_clusters()['Clusters'] == []
            print('ARC two teams, participant denial, dropped connection, console at 1440 and 390, Scalar Send readback, restart and cleanup passed.')
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()


if __name__ == '__main__':
    main()
