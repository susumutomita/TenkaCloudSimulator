"""AWS IoT rules through the real binary and the pinned boto3.

A message of Publish and the uplinks of a LoRaWAN device run rules whose
actions reach every target the simulator has, with the authority of a local
role. Refusals, denials, the error action, a restart, a second team and the
deletion of a rule are read back from the targets.
"""
import io
import json
from pathlib import Path
import tempfile
import time
import zipfile

from aws_catalog import Team, refused

ACCOUNT = '000000000000'
SOURCE = '''def handler(event, context):
    assert event == {"t": 31, "device": "a1"}, event
'''


def trusting(*services):
    return json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Principal': {'Service': service}, 'Action': 'sts:AssumeRole'} for service in services]})


def allowing(*statements):
    return json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': actions, 'Resource': resource} for actions, resource in statements]})


def records(team):
    return team.control('POST', '/_simulator/v1/iot/rule-actions', {'region': 'us-east-1'})['actions']


def settled(team, ready):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        found = records(team)
        if ready(found):
            return found
        time.sleep(0.2)
    raise AssertionError(records(team))


def bodies(sqs, url, count):
    found, deadline = [], time.monotonic() + 15
    while len(found) < count and time.monotonic() < deadline:
        for message in sqs.receive_message(QueueUrl=url, MaxNumberOfMessages=10).get('Messages', []):
            found.append(message['Body'])
            sqs.delete_message(QueueUrl=url, ReceiptHandle=message['ReceiptHandle'])
        time.sleep(0.1)
    assert len(found) == count, found
    return sorted(found)


def every_action(team):
    """One message reaches all eight targets with the role of the rule."""
    iot, data, sqs, sns, s3, dynamodb, logs, functions, iam = map(team.client, ('iot', 'iot-data', 'sqs', 'sns', 's3', 'dynamodb', 'logs', 'lambda', 'iam'))
    queue = {name: sqs.create_queue(QueueName=name)['QueueUrl'] for name in ('readings', 'errors', 'alerts', 'copies')}
    topic = sns.create_topic(Name='alerts')['TopicArn']
    sns.subscribe(TopicArn=topic, Protocol='sqs', Endpoint=f'arn:aws:sqs:us-east-1:{ACCOUNT}:alerts')
    s3.create_bucket(Bucket='iot-readings')
    for table in ('events', 'columns'):
        dynamodb.create_table(TableName=table, BillingMode='PAY_PER_REQUEST', KeySchema=[{'AttributeName': 'device', 'KeyType': 'HASH'}],
                              AttributeDefinitions=[{'AttributeName': 'device', 'AttributeType': 'S'}])
    logs.create_log_group(logGroupName='iot')
    role = iam.create_role(RoleName='rules', AssumeRolePolicyDocument=trusting('iot.amazonaws.com', 'iotwireless.amazonaws.com'))['Role']['Arn']
    iam.put_role_policy(RoleName='rules', PolicyName='targets', PolicyDocument=allowing(
        ('sqs:SendMessage', '*'), ('sns:Publish', topic), ('s3:PutObject', 'arn:aws:s3:::iot-readings/*'), ('dynamodb:PutItem', '*'),
        (['logs:CreateLogStream', 'logs:PutLogEvents'], '*'),
        ('iot:Publish', [f'arn:aws:iot:us-east-1:{ACCOUNT}:topic/{name}' for name in ('copies/a1', 'lorawan/up', '$aws/rules/uplinks')])))
    runner = iam.create_role(RoleName='runner', AssumeRolePolicyDocument=trusting('lambda.amazonaws.com'))['Role']['Arn']
    code = io.BytesIO()
    with zipfile.ZipFile(code, 'w') as archive:
        archive.writestr('app.py', SOURCE)
    function = functions.create_function(FunctionName='check', Runtime='python3.12', Role=runner, Handler='app.handler', Timeout=10,
                                         Code={'ZipFile': code.getvalue()})['FunctionArn']
    rule = f'arn:aws:iot:us-east-1:{ACCOUNT}:rule/'
    functions.add_permission(FunctionName='check', StatementId='iot', Action='lambda:InvokeFunction', Principal='iot.amazonaws.com', SourceArn=rule + 'fan')

    fan = {'sql': "SELECT t, topic(2) AS device FROM 'dev/+/up' WHERE t > 30", 'awsIotSqlVersion': '2016-03-23', 'actions': [
        {'sqs': {'roleArn': role, 'queueUrl': queue['readings'], 'useBase64': False}},
        {'sns': {'roleArn': role, 'targetArn': topic, 'messageFormat': 'RAW'}},
        {'s3': {'roleArn': role, 'bucketName': 'iot-readings', 'key': '${topic(2)}/${t}.json'}},
        {'dynamoDB': {'roleArn': role, 'tableName': 'events', 'hashKeyField': 'device', 'hashKeyValue': '${topic(2)}', 'payloadField': 'reading'}},
        {'dynamoDBv2': {'roleArn': role, 'putItem': {'tableName': 'columns'}}},
        {'cloudwatchLogs': {'roleArn': role, 'logGroupName': 'iot'}},
        {'lambda': {'functionArn': function}},
        {'republish': {'roleArn': role, 'topic': 'copies/${topic(2)}', 'qos': 1}}]}
    iot.create_topic_rule(ruleName='fan', topicRulePayload=fan, tags='team=blue&note=a%20b')
    iot.create_topic_rule(ruleName='copies', topicRulePayload={'sql': "SELECT *, clientid() AS client FROM 'copies/#'", 'actions': [
        {'sqs': {'roleArn': role, 'queueUrl': queue['copies']}}]})
    stored = iot.get_topic_rule(ruleName='fan')
    assert stored['ruleArn'] == rule + 'fan' and stored['rule']['sql'] == fan['sql'] and stored['rule']['actions'] == fan['actions'], stored
    assert stored['rule']['ruleDisabled'] is False and stored['rule']['createdAt'], stored
    assert {tag['Key']: tag['Value'] for tag in iot.list_tags_for_resource(resourceArn=rule + 'fan')['tags']} == {'team': 'blue', 'note': 'a b'}
    listed = iot.list_topic_rules(ruleDisabled=False)['rules']
    assert [(r['ruleName'], r['topicPattern']) for r in listed] == [('fan', 'dev/+/up'), ('copies', 'copies/#')], listed

    data.publish(topic='dev/a1/up', payload=b'{"t": 31, "secret": "x"}')
    data.publish(topic='dev/a1/up', payload=b'{"t": 30}')
    found = settled(team, lambda all: len(all) == 10 and not any('not ended' in r['detail'] for r in all))
    assert sorted(r['status'] for r in found) == ['DELIVERED'] * 9 + ['SKIPPED'], found
    [ran] = [r for r in found if r['action'] == 'lambda']
    assert ran['detail'] == 'The function ran without an error.' and ran['resource'] == function, ran
    result = '{"device":"a1","t":31}'
    assert bodies(sqs, queue['readings'], 1) == [result]
    [notification] = bodies(sqs, queue['alerts'], 1)
    assert json.loads(notification)['Message'] == result, notification
    assert s3.get_object(Bucket='iot-readings', Key='a1/31.json')['Body'].read().decode() == result
    assert dynamodb.get_item(TableName='events', Key={'device': {'S': 'a1'}})['Item'] == {
        'device': {'S': 'a1'}, 'reading': {'M': {'device': {'S': 'a1'}, 't': {'N': '31'}}}}
    assert dynamodb.get_item(TableName='columns', Key={'device': {'S': 'a1'}})['Item'] == {'device': {'S': 'a1'}, 't': {'N': '31'}}
    [event] = logs.get_log_events(logGroupName='iot', logStreamName='fan')['events']
    assert event['message'] == result, event
    assert bodies(sqs, queue['copies'], 1) == ['{"client":"n/a","device":"a1","t":31}']
    return role, queue, fan


def failures(team, role, queue):
    """Refused rules are not stored, and a failed action reaches the error action."""
    iot, data, sqs, functions = map(team.client, ('iot', 'iot-data', 'sqs', 'lambda'))
    target = {'sqs': {'roleArn': role, 'queueUrl': queue['readings']}}
    for sql, action, code in (
            ("SELECT CASE t WHEN 1 THEN 2 END AS x FROM 'a'", target, 'SqlParseException'),
            ("SELECT * FROM '$aws/things/a/shadow/update'", target, 'SqlParseException'),
            ("SELECT * FROM 'a'", {'sqs': {**target['sqs'], 'queueUrl': queue['readings'] + '.fifo'}}, 'InvalidRequestException'),
            ("SELECT * FROM 'a'", {'republish': {'roleArn': role, 'topic': '$$aws/things/a/shadow/update'}}, 'InvalidRequestException'),
            ("SELECT * FROM 'a'", {'kinesis': {'roleArn': role, 'streamName': 's', 'partitionKey': 'k'}}, 'InvalidRequestException')):
        refused(code, lambda: iot.create_topic_rule(ruleName='refused', topicRulePayload={'sql': sql, 'actions': [action]}), 400)
    refused('UnauthorizedException', lambda: iot.get_topic_rule(ruleName='refused'), 401)
    refused('ResourceAlreadyExistsException', lambda: iot.create_topic_rule(ruleName='fan', topicRulePayload={'sql': "SELECT * FROM 'a'", 'actions': []}), 409)
    refused('InvalidRequestException', lambda: data.publish(topic='$aws/rules/fan', payload=b'x', retain=True), 400)

    function = functions.get_function_configuration(FunctionName='check')['FunctionArn']
    iot.create_topic_rule(ruleName='failing', topicRulePayload={'sql': 'SELECT *', 'actions': [
        {'lambda': {'functionArn': function}},  # its policy allows only the rule fan
        {'republish': {'roleArn': role, 'topic': 'elsewhere'}},
        {'sqs': {'roleArn': role, 'queueUrl': queue['readings'] + '-gone'}}, target],
        'errorAction': {'sqs': {'roleArn': role, 'queueUrl': queue['errors']}}})
    data.publish(topic='$aws/rules/failing/x/y', payload=b'{}')
    [text] = bodies(sqs, queue['errors'], 1)
    report = json.loads(text)
    assert (report['ruleName'], report['topic'], report['clientId'], report['base64OriginalPayload']) == ('failing', 'x/y', 'n/a', 'e30='), report
    assert [f['failedAction'] for f in report['failures']] == ['LambdaAction', 'RepublishAction', 'SqsAction'], report
    assert 'resource policy' in report['failures'][0]['errorMessage'] and 'not allowed to perform iot:Publish' in report['failures'][1]['errorMessage'], report
    assert bodies(sqs, queue['readings'], 1) == ['{}']
    assert [r['traceId'] for r in records(team)[:5]] == [report['cloudwatchTraceId']] * 5
    # What one action cannot take stops neither the other actions nor the simulator.
    iot.create_topic_rule(ruleName='deep', topicRulePayload={'sql': 'SELECT *', 'actions': [
        {'dynamoDBv2': {'roleArn': role, 'putItem': {'tableName': 'columns'}}}, {'lambda': {'functionArn': '${x}' * 2000}}, target]})
    data.publish(topic='$aws/rules/deep/x', payload=b'{"x":' + b'[' * 6000 + b']' * 6000 + b'}')
    assert [len(text) for text in bodies(sqs, queue['readings'], 1)] == [12006]
    assert [(r['action'], r['status']) for r in records(team)[:3]] == [('sqs', 'DELIVERED'), ('lambda', 'FAILED'), ('dynamoDBv2', 'FAILED')]
    data.publish(topic='$aws/rules/gone/x', payload=b'{}')
    assert records(team)[0]['detail'].startswith('RuleNotFound')


def denials(team, role):
    def client(name, principal, *statements):
        team.control('PUT', f'/_simulator/v1/iam/principals/{principal}/policy', json.loads(allowing(*statements)))
        return team.client(name, token=team.control('POST', '/_simulator/v1/access', {'Principal': principal})['AccessToken'])
    rules = f'arn:aws:iot:us-east-1:{ACCOUNT}:rule/*'
    author = client('iot', 'author', ('iot:CreateTopicRule', rules))
    payload = {'sql': "SELECT * FROM 'a'", 'actions': [{'republish': {'roleArn': role, 'topic': 'copies/a1'}}]}
    refused('AccessDeniedException', lambda: author.create_topic_rule(ruleName='passed', topicRulePayload=payload), 403)  # iam:PassRole
    refused('AccessDeniedException', lambda: author.create_topic_rule(ruleName='tagged', topicRulePayload={**payload, 'actions': []}, tags='a=b'), 403)
    refused('AccessDeniedException', lambda: author.list_topic_rules(), 403)
    author.create_topic_rule(ruleName='mine', topicRulePayload={**payload, 'actions': []})
    sender = client('iot-data', 'sender', ('iot:Publish', f'arn:aws:iot:us-east-1:{ACCOUNT}:topic/$aws/rules/copies/*'))
    refused('AccessDeniedException', lambda: sender.publish(topic='$aws/rules/fan/x', payload=b'{}'), 403)
    sender.publish(topic='$aws/rules/copies/x', payload=b'\xff')  # nothing can be selected beside *
    sender.publish(topic='$aws/rules/copies/x', payload=b'')


def wireless(team, role, queue):
    """The Hello uplink reaches the rule and the topic of a destination."""
    iot, sqs, lora, iam = map(team.client, ('iot', 'sqs', 'iotwireless', 'iam'))
    lora.create_destination(Name='rule', ExpressionType='RuleName', Expression='uplinks', RoleArn=role)
    lora.create_destination(Name='topic', ExpressionType='MqttTopic', Expression='lorawan/up', RoleArn=role)
    profile, service = lora.create_device_profile(Name='p')['Id'], lora.create_service_profile(Name='s')['Id']
    device = lora.create_wireless_device(Type='LoRaWAN', Name='sensor', DestinationName='rule', LoRaWAN={
        'DevEui': '0011223344556677', 'DeviceProfileId': profile, 'ServiceProfileId': service, 'OtaaV1_0_x': {'AppKey': '0' * 32, 'AppEui': '0' * 16}})['Id']
    assert 'Nothing was delivered: RuleNotFound: The rule uplinks does not exist' in lora.test_wireless_device(Id=device)['Result']
    iot.create_topic_rule(ruleName='uplinks', topicRulePayload={
        'sql': "SELECT *, decode(PayloadData, 'base64') AS text, topic() AS topic, WirelessMetadata.LoRaWAN.FPort AS FPort FROM 'lorawan/#'",
        'awsIotSqlVersion': '2016-03-23', 'actions': [{'sqs': {'roleArn': role, 'queueUrl': queue['readings']}}]})
    for destination, topic in (('rule', ''), ('topic', 'lorawan/up')):
        lora.update_wireless_device(Id=device, DestinationName=destination)
        result = lora.test_wireless_device(Id=device)['Result']
        assert 'Nothing' not in result, result
        uplink = json.loads(bodies(sqs, queue['readings'], 1)[0])
        stamp = uplink['WirelessMetadata']['LoRaWAN'].pop('Timestamp')
        assert stamp[:16] == lora.get_wireless_device_statistics(WirelessDeviceId=device)['LastUplinkReceivedAt'][:16]
        assert uplink == {'WirelessDeviceId': device, 'PayloadData': 'SGVsbG8=', 'text': 'Hello', 'topic': topic,
                          'WirelessMetadata': {'LoRaWAN': {'DevEui': '0011223344556677'}}}, uplink
    iam.update_assume_role_policy(RoleName='rules', PolicyDocument=trusting('iot.amazonaws.com'))
    assert 'must exist in this account and trust iotwireless.amazonaws.com' in lora.test_wireless_device(Id=device)['Result']


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(Path(first)), Team(Path(second))
        team.start()
        try:
            role, queue, fan = every_action(team)
            failures(team, role, queue)
            denials(team, role)
            wireless(team, role, queue)

            iot, data, sqs = map(team.client, ('iot', 'iot-data', 'sqs'))
            assert bodies(sqs, queue['copies'], 1) == ['{"client":"n/a"}']  # of the sender
            # Accepted right before the stop: the message runs once, before or after it.
            data.publish(topic='copies/last', payload=b'{"n": 1}')
            team.stop()
            team.start()
            assert bodies(sqs, queue['copies'], 1) == ['{"client":"n/a","n":1}']
            assert iot.get_topic_rule(ruleName='fan')['rule']['actions'] == fan['actions']
            iot.disable_topic_rule(ruleName='fan')
            assert [r['ruleName'] for r in iot.list_topic_rules(ruleDisabled=True)['rules']] == ['fan']
            iot.replace_topic_rule(ruleName='fan', topicRulePayload={'sql': "SELECT * FROM 'new'", 'actions': []})
            replaced = iot.get_topic_rule(ruleName='fan')['rule']
            assert replaced['ruleDisabled'] is False and replaced['actions'] == [] and 'awsIotSqlVersion' not in replaced, replaced
            iot.delete_topic_rule(ruleName='copies')
            data.publish(topic='copies/after', payload=b'{}')
            time.sleep(1.5)
            assert bodies(sqs, queue['copies'], 0) == [] and 'Messages' not in sqs.receive_message(QueueUrl=queue['copies'])

            other.start()
            assert other.client('iot').list_topic_rules()['rules'] == [] and records(other) == []
        finally:
            for running in (team, other):
                if running.process:
                    running.stop()
    print('AWS IoT rules: eight actions, SQL, refusals, denials, error action, wireless uplinks, restart, a second team and deletion passed.')


if __name__ == '__main__':
    main()
