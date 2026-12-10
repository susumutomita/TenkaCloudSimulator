"""Exercise EventBridge event routing into SQS with the official SDK.

PutEvents is matched against the enabled rules of a custom event bus and
delivered, in process, to a Standard SQS queue or another custom bus. One real
simulator binary runs on loopback, including a restart. No AWS account or network.
Not run by CI unless listed in a workflow step.
"""
import json
import tempfile

from aws_catalog import Team, refused

QUEUE = 'arn:aws:sqs:us-east-1:000000000000:orders'


def deliveries(team):
    return team.control('GET', '/_simulator/v1/events/us-east-1/deliveries')['deliveries']


def principal(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            events, sqs = team.client('events'), team.client('sqs')
            url = sqs.create_queue(QueueName='orders')['QueueUrl']
            events.create_event_bus(Name='shop')
            events.create_event_bus(Name='audit')
            pattern = json.dumps({'source': ['shop'], 'detail': {'status': ['PAID'], 'amount': [{'numeric': ['>=', 100]}]}})
            events.put_rule(Name='big-paid', EventBusName='shop', EventPattern=pattern)
            events.put_rule(Name='mirror', EventBusName='shop', EventPattern=json.dumps({'source': ['shop']}))
            events.put_rule(Name='audit-all', EventBusName='audit', EventPattern=json.dumps({'source': ['shop']}))
            events.put_targets(Rule='big-paid', EventBusName='shop', Targets=[
                {'Id': 'queue', 'Arn': QUEUE, 'InputTransformer': {
                    'InputPathsMap': {'amount': '$.detail.amount', 'id': '$.id'},
                    'InputTemplate': '{"order":"<id>","amount":<amount>,"rule":<aws.events.rule-name>}'}}])
            events.put_targets(Rule='mirror', EventBusName='shop', Targets=[{'Id': 'audit', 'Arn': 'arn:aws:events:us-east-1:000000000000:event-bus/audit'}])
            events.put_targets(Rule='audit-all', EventBusName='audit', Targets=[{'Id': 'gone', 'Arn': 'arn:aws:sqs:us-east-1:000000000000:ghost'}])

            # Targets and patterns the simulator cannot honour are refused, not stored.
            refused('ValidationException', lambda: events.put_targets(Rule='mirror', EventBusName='shop', Targets=[
                {'Id': 'fn', 'Arn': 'arn:aws:lambda:us-east-1:000000000000:function:f'}]), 400)
            refused('InvalidEventPatternException', lambda: events.put_rule(Name='bad', EventBusName='shop', EventPattern='{"source":[{"wildcard":"s*"}]}'), 400)
            refused('ValidationException', lambda: events.put_rule(Name='timer', EventBusName='shop', ScheduleExpression='rate(1 minute)'), 400)

            put = events.put_events(Entries=[
                {'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Order', 'Detail': json.dumps({'status': 'PAID', 'amount': 150})},
                {'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Order', 'Detail': json.dumps({'status': 'PAID', 'amount': 5})},
                {'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Order', 'Detail': 'not json'}])
            assert put['FailedEntryCount'] == 1 and put['Entries'][2]['ErrorCode'] == 'MalformedDetail', put
            first = put['Entries'][0]['EventId']
            received = sqs.receive_message(QueueUrl=url, MaxNumberOfMessages=10)['Messages']
            assert [json.loads(m['Body']) for m in received] == [{'order': first, 'amount': 150, 'rule': 'big-paid'}], received

            records = {(r['eventBus'], r['targetId'], r['eventId']): r for r in deliveries(team)}
            assert records[('shop', 'queue', first)]['status'] == 'DELIVERED'
            assert records[('shop', 'audit', first)]['status'] == 'DELIVERED'
            ghost = records[('audit', 'gone', first)]
            assert ghost['status'] == 'FAILED' and 'NonExistentQueue' in ghost['detail'], ghost

            # Delivery needs the caller's sqs:SendMessage because there are no resource policies.
            weak = team.client('events', principal(team, 'only-events', [{'Effect': 'Allow', 'Action': 'events:PutEvents', 'Resource': '*'}]))
            second = weak.put_events(Entries=[{'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Order', 'Detail': json.dumps({'status': 'PAID', 'amount': 500})}])
            assert second['FailedEntryCount'] == 0
            denied = [r for r in deliveries(team) if r['eventId'] == second['Entries'][0]['EventId'] and r['targetId'] == 'queue']
            assert denied and denied[0]['status'] == 'FAILED' and 'AccessDenied' in denied[0]['detail'], denied
            assert 'Messages' not in sqs.receive_message(QueueUrl=url, MaxNumberOfMessages=10)

            # A rule with targets is not deleted; the bus is not deleted while it has rules.
            refused('ValidationException', lambda: events.delete_rule(Name='big-paid', EventBusName='shop'), 400)

            team.stop()
            team.start()
            events, sqs = team.client('events'), team.client('sqs')
            assert [t['Id'] for t in events.list_targets_by_rule(Rule='big-paid', EventBusName='shop')['Targets']] == ['queue']
            assert any(r['eventId'] == first for r in deliveries(team))
            third = events.put_events(Entries=[{'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Order', 'Detail': json.dumps({'status': 'PAID', 'amount': 100})}])
            messages = sqs.receive_message(QueueUrl=url, MaxNumberOfMessages=10)['Messages']
            assert json.loads(messages[0]['Body'])['order'] == third['Entries'][0]['EventId']

            for rule, bus in (('big-paid', 'shop'), ('mirror', 'shop'), ('audit-all', 'audit')):
                ids = [t['Id'] for t in events.list_targets_by_rule(Rule=rule, EventBusName=bus)['Targets']]
                events.remove_targets(Rule=rule, EventBusName=bus, Ids=ids)
                events.delete_rule(Name=rule, EventBusName=bus)
            events.delete_event_bus(Name='shop')
            events.delete_event_bus(Name='audit')
        finally:
            if team.process is not None:
                team.stop()
    print('EventBridge routing into SQS and another bus, input transformation, failed-delivery records, refusals, '
          'caller authorization, restart persistence and cleanup passed.')


if __name__ == '__main__':
    main()
