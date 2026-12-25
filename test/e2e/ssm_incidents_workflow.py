"""Drive an Incident Manager workflow through the built binary, boto3, the console and Scalar.

Run by hand (no CI step runs it):
SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=/abs/playwright \
python3 -B test/e2e/ssm_incidents_workflow.py

Two teams own separate processes, databases and token authorities. The script
starts incidents from a response plan with deduplication and client tokens,
writes timeline events and related items, checks iam:PassRole and TagResource
on response plan creation, refuses a participant identity without changing
anything, drops a request mid-body, resolves an incident and adds a note in the
Cloudscape panel at 1440x960 and 390x844, compares the Scalar "Send" readback
with boto3 value for value, restarts the process,
checks the other team sees nothing, and deletes everything with the
replication set. ssm_contacts.py covers contacts, topics, rules and alarms.
"""
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile

from aws_catalog import Team, refused

ACCOUNT = '000000000000'
CONTACT = 'arn:aws:ssm-contacts:us-east-1:' + ACCOUNT + ':contact/oncall'
CONSOLE = Path(__file__).with_name('ssm_incidents_console.cjs')


def records(sdk, **filters):
    pages = sdk.get_paginator('list_incident_records').paginate(PaginationConfig={'PageSize': 2}, **filters)
    return [r for page in pages for r in page['incidentRecordSummaries']]


def raw(team, path, body, declared=None):
    """Send one native request by hand; with declared > len(body) the body is cut short and the socket closed."""
    head = (f'POST {path} HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\nX-Simulator-Token: {team.token}\r\n'
            'X-Simulator-Service: ssm-incidents\r\nX-Simulator-Region: us-east-1\r\nContent-Type: application/json\r\n'
            f'Content-Length: {declared or len(body)}\r\nConnection: close\r\n\r\n').encode()
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as conn:
        conn.sendall(head + body)
        if declared:
            return None
        data = b''
        while chunk := conn.recv(65536):
            data += chunk
    return int(data.split(b' ', 2)[1])


def main():
    playwright = os.environ.get('PLAYWRIGHT_MODULE')
    assert playwright and os.path.isabs(playwright), 'Provide the absolute path of the Node Playwright module in PLAYWRIGHT_MODULE'
    with tempfile.TemporaryDirectory(prefix='tcsim-incidents-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-incidents-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            sdk = team.client('ssm-incidents')
            plan = sdk.create_response_plan(name='checkout', displayName='Checkout', engagements=[CONTACT],
                incidentTemplate={'title': 'Checkout outage', 'impact': 2, 'dedupeString': 'checkout-5xx', 'incidentTags': {'service': 'checkout'}})['arn']
            batch = sdk.create_response_plan(name='batch', incidentTemplate={'title': 'Batch delay', 'impact': 4})['arn']

            # The replication set is the prerequisite: a refused start stores nothing.
            refused('ResourceNotFoundException', lambda: sdk.start_incident(responsePlanArn=plan), 404)
            assert not records(sdk)
            replication = sdk.create_replication_set(regions={'us-east-1': {}}, clientToken='set-1')['arn']
            assert sdk.create_replication_set(regions={'us-east-1': {}}, clientToken='set-1')['arn'] == replication
            refused('ServiceQuotaExceededException', lambda: sdk.create_replication_set(regions={'us-west-2': {}}), 402)
            # The plan engages a contact, which must exist: otherwise nothing starts.
            refused('ResourceNotFoundException', lambda: sdk.start_incident(responsePlanArn=plan), 404)
            assert not records(sdk)
            assert team.client('ssm-contacts').create_contact(Alias='oncall', Type='PERSONAL', Plan={'Stages': []})['ContactArn'] == CONTACT

            # Deduplication and client tokens.
            first = sdk.start_incident(responsePlanArn=plan, clientToken='start-1')['incidentRecordArn']
            assert first.startswith('arn:aws:ssm-incidents::' + ACCOUNT + ':incident-record/checkout/')
            assert sdk.start_incident(responsePlanArn=plan, clientToken='start-1')['incidentRecordArn'] == first
            refused('ConflictException', lambda: sdk.start_incident(responsePlanArn=plan, clientToken='start-1', title='Other'), 409)
            assert sdk.start_incident(responsePlanArn=plan, title='Duplicate page')['incidentRecordArn'] == first
            delayed = [sdk.start_incident(responsePlanArn=batch, impact=5)['incidentRecordArn'] for _ in range(2)]
            assert len(set(delayed)) == 2 and first not in delayed
            listed = records(sdk)
            assert [r['arn'] for r in listed] == [first, *delayed], listed
            assert [r['arn'] for r in records(sdk, filters=[{'key': 'impact', 'condition': {'equals': {'integerValues': [2]}}}])] == [first]
            record = sdk.get_incident_record(arn=first)['incidentRecord']
            assert record['title'] == 'Checkout outage' and record['status'] == 'OPEN' and record['dedupeString'] == 'checkout-5xx'
            assert 'automationExecutions' not in record or record['automationExecutions'] == []
            assert sdk.list_tags_for_resource(resourceArn=first)['tags'] == {'service': 'checkout'}

            # Timeline events and related items.
            item = sdk.update_related_items(incidentRecordArn=first, relatedItemsUpdate={'itemToAdd': {
                'identifier': {'type': 'OTHER', 'value': {'url': 'https://runbooks.example.test/checkout'}}, 'title': 'runbook'}})
            assert item == {'ResponseMetadata': item['ResponseMetadata']}
            [related] = sdk.list_related_items(incidentRecordArn=first)['relatedItems']
            generated = related['generatedId']
            refused('ConflictException', lambda: sdk.update_related_items(incidentRecordArn=first, relatedItemsUpdate={'itemToAdd': {
                'identifier': {'type': 'OTHER', 'value': {'url': 'https://runbooks.example.test/checkout'}}, 'title': 'runbook'}}), 409)
            late = sdk.create_timeline_event(incidentRecordArn=first, eventTime='2026-12-01T10:05:00Z', eventType='Custom Event',
                eventData='"rollback finished"', eventReferences=[{'relatedItemId': generated}])['eventId']
            early = sdk.create_timeline_event(incidentRecordArn=first, eventTime='2026-12-01T10:00:00Z', eventType='Note', eventData='paged nobody')['eventId']
            # The newest event is first by default; the start is an event of the service itself.
            events = sdk.list_timeline_events(incidentRecordArn=first)['eventSummaries']
            [started] = [e['eventId'] for e in events if e['eventId'] not in (early, late)]
            order = [e['eventId'] for e in sorted(events, key=lambda e: e['eventTime'])]
            assert [e['eventId'] for e in events] == order[::-1], events
            assert [e['eventId'] for e in sdk.list_timeline_events(incidentRecordArn=first, sortOrder='ASCENDING')['eventSummaries']] == order
            assert sdk.get_timeline_event(incidentRecordArn=first, eventId=started)['event']['eventData'] == '"Incident Started"'
            refused('ValidationException', lambda: sdk.delete_timeline_event(incidentRecordArn=first, eventId=started), 400)
            sdk.update_timeline_event(incidentRecordArn=first, eventId=early, eventData='paged nobody (edited)')
            assert sdk.get_timeline_event(incidentRecordArn=first, eventId=early)['event']['eventData'] == 'paged nobody (edited)'
            refused('ValidationException', lambda: sdk.create_timeline_event(incidentRecordArn=first, eventTime='2026-12-01T10:00:00Z', eventType='Deploy', eventData='x'), 400)

            # The Automation role of a response plan needs iam:PassRole; a denied create stores nothing.
            role = 'arn:aws:iam::' + ACCOUNT + ':role/incident-runbook'
            team.control('PUT', '/_simulator/v1/iam/principals/plan-author/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['ssm-incidents:CreateResponsePlan', 'ssm-incidents:ListResponsePlans'], 'Resource': '*'}]})
            author = team.client('ssm-incidents', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'plan-author'})['AccessToken'])
            runbook = {'name': 'runbook', 'incidentTemplate': {'title': 'Runbook', 'impact': 3},
                       'actions': [{'ssmAutomation': {'roleArn': role, 'documentName': 'AWS-RestartEC2Instance'}}]}
            refused('AccessDeniedException', lambda: author.create_response_plan(**runbook), 403)
            refused('AccessDeniedException', lambda: author.create_response_plan(name='tagged', incidentTemplate={'title': 'T', 'impact': 3}, tags={'k': 'v'}), 403)
            assert len(author.list_response_plans()['responsePlanSummaries']) == 2
            team.control('PUT', '/_simulator/v1/iam/principals/plan-author/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['ssm-incidents:CreateResponsePlan', 'ssm-incidents:DeleteResponsePlan'], 'Resource': '*'},
                {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': role}]})
            created = author.create_response_plan(**runbook)['arn']
            assert sdk.get_response_plan(arn=created)['actions'][0]['ssmAutomation']['roleArn'] == role
            author.delete_response_plan(arn=created)

            # A participant identity: allowed reads, explicit deny and a missing allow change nothing.
            team.control('PUT', '/_simulator/v1/iam/principals/incident-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['ssm-incidents:Get*', 'ssm-incidents:List*', 'ssm-incidents:UpdateIncidentRecord'], 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'ssm-incidents:UpdateIncidentRecord', 'Resource': first}]})
            reader = team.client('ssm-incidents', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'incident-reader'})['AccessToken'])
            assert [r['arn'] for r in records(reader)] == [first, *delayed]
            refused('AccessDeniedException', lambda: reader.update_incident_record(arn=first, status='RESOLVED'), 403)
            refused('AccessDeniedException', lambda: reader.start_incident(responsePlanArn=batch), 403)
            refused('AccessDeniedException', lambda: reader.delete_incident_record(arn=delayed[0]), 403)
            reader.update_incident_record(arn=delayed[1], summary='Reader summary')
            assert sdk.get_incident_record(arn=first)['incidentRecord']['status'] == 'OPEN'
            assert sdk.get_incident_record(arn=delayed[1])['incidentRecord']['summary'] == 'Reader summary'
            assert len(records(sdk)) == 3

            # A request whose body never arrives stores nothing; the same route answers a complete request.
            body = json.dumps({'responsePlanArn': batch, 'title': 'Cut short'}).encode()
            raw(team, '/startIncident', body[:20], declared=len(body) + 64)
            assert raw(team, '/listIncidentRecords', b'{}') == 200
            assert len(records(sdk)) == 3 and all(r['title'] != 'Cut short' for r in records(sdk))

            # Console and Scalar: resolve the first incident and add a note in the panel, read back with Send.
            result = subprocess.run(['node', str(CONSOLE)], env={**os.environ, 'PLAYWRIGHT_MODULE': playwright,
                'SIMULATOR_ENDPOINT': team.endpoint, 'SIMULATOR_TOKEN': team.token, 'INCIDENT_ARN': first, 'INCIDENT_TITLE': 'Checkout outage'},
                capture_output=True, text=True, timeout=240)
            assert result.returncode == 0, result.stdout[-2000:] + result.stderr[-2000:]
            print(result.stdout.strip())
            resolved = sdk.get_incident_record(arn=first)['incidentRecord']
            assert resolved['status'] == 'RESOLVED' and resolved['resolvedTime'] >= resolved['creationTime']
            # Scalar Send and the SDK read the same stored value: epoch seconds with milliseconds.
            [scalar] = [json.loads(line[7:]) for line in result.stdout.splitlines() if line.startswith('SCALAR ')]
            assert scalar['status'] == resolved['status'], scalar
            assert scalar['resolvedTime'] == resolved['resolvedTime'].timestamp(), (scalar, resolved['resolvedTime'])
            notes = [e for e in sdk.list_timeline_events(incidentRecordArn=first)['eventSummaries'] if e['eventType'] == 'Note']
            texts = {sdk.get_timeline_event(incidentRecordArn=first, eventId=e['eventId'])['event']['eventData'] for e in notes}
            assert texts == {'paged nobody (edited)', 'Mitigated from the console'}, texts
            refused('ValidationException', lambda: sdk.update_incident_record(arn=first, status='OPEN'), 400)

            # A resolved incident absorbs nothing: the same dedupe string starts a new incident.
            second = sdk.start_incident(responsePlanArn=plan)['incidentRecordArn']
            assert second != first and len(records(sdk)) == 4
            assert [r['arn'] for r in records(sdk, filters=[{'key': 'status', 'condition': {'equals': {'stringValues': ['OPEN']}}}])] == [*delayed, second]

            # Restart: the same database answers the same state.
            team.stop()
            team.start()
            sdk = team.client('ssm-incidents')
            assert sdk.get_incident_record(arn=first)['incidentRecord']['resolvedTime'] == resolved['resolvedTime']
            assert len(sdk.list_timeline_events(incidentRecordArn=first)['eventSummaries']) == 5
            assert sdk.list_related_items(incidentRecordArn=first)['relatedItems'][0]['generatedId'] == generated
            assert sdk.get_response_plan(arn=plan)['engagements'] == [CONTACT]
            # Global service: another simulator Region reads the same records.
            assert len(records(team.client('ssm-incidents', region='ap-northeast-1'))) == 4

            # Team isolation: separate process, database and token authority.
            foreign = other.client('ssm-incidents')
            assert foreign.list_response_plans()['responsePlanSummaries'] == [] and records(foreign) == []
            assert foreign.list_replication_sets()['replicationSetArns'] == []
            refused('ResourceNotFoundException', lambda: foreign.get_incident_record(arn=first), 404)
            try:
                other.client('ssm-incidents', token=team.token).list_response_plans()
                raise AssertionError('a token from another team was accepted')
            except Exception as error:
                assert getattr(error, 'response', {}).get('ResponseMetadata', {}).get('HTTPStatusCode') == 401, error

            refused('UnknownOperationException', lambda: sdk.list_incident_findings(incidentRecordArn=first), 501)

            # Cleanup: deletion protection refuses, then the set deletes every record.
            sdk.update_deletion_protection(arn=replication, deletionProtected=True)
            refused('ValidationException', lambda: sdk.delete_replication_set(arn=replication), 400)
            assert len(records(sdk)) == 4
            sdk.update_deletion_protection(arn=replication, deletionProtected=False)
            sdk.delete_replication_set(arn=replication)
            assert sdk.list_replication_sets()['replicationSetArns'] == []
            assert sdk.list_response_plans()['responsePlanSummaries'] == [] and records(sdk) == []
            refused('ResourceNotFoundException', lambda: sdk.get_incident_record(arn=first), 404)
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Incident Manager: prerequisite, dedupe and client tokens, timeline and related items, PassRole and TagResource on plans, participant deny, '
          'cut-short request, console resolve and note, Scalar Send readback equal to the SDK, restart, Region and team isolation, cleanup passed.')


if __name__ == '__main__':
    main()
