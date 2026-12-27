"""CloudFormation custom resources and the HTTP of a function, through the real
binary and boto3: seed, grade over the own API, roll back, stop in the middle,
retry a deletion, and two teams that do not see each other."""
from concurrent.futures import ThreadPoolExecutor
import json
import tempfile
import time

from aws_catalog import Config, Team, refused

TEMPLATE = '''
Parameters:
  Mode: {Type: String, Default: seed}
Resources:
  Evidence:
    Type: AWS::S3::Bucket
    Properties: {BucketName: !Sub '${AWS::StackName}-evidence'}
  Role:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Principal: {Service: lambda.amazonaws.com}, Action: 'sts:AssumeRole'}]}
      Policies:
        - PolicyName: evidence
          PolicyDocument:
            Version: '2012-10-17'
            Statement: [{Effect: Allow, Action: ['s3:PutObject', 's3:GetObject', 's3:DeleteObject'], Resource: !Sub 'arn:aws:s3:::${AWS::StackName}-evidence/*'}]
  App:
    Type: AWS::Lambda::Function
    Properties:
      FunctionName: !Sub '${AWS::StackName}-app'
      Runtime: python3.12
      Handler: index.handler
      Timeout: 25
      Role: !GetAtt Role.Arn
      Environment:
        Variables:
          BUCKET: !Ref Evidence
          API: !Sub 'https://${Api}.execute-api.${AWS::Region}.amazonaws.com/prod'
      Code:
        ZipFile: |
          import json, os, time, urllib.error, urllib.request
          import boto3
          s3 = boto3.client('s3')
          def ask(url, headers={}, data=None):
              request = urllib.request.Request(url, data=data, headers=headers)
              try:
                  with urllib.request.urlopen(request, timeout=20) as answer:
                      return answer.status, answer.read().decode()
              except urllib.error.HTTPError as error:
                  return error.code, error.read().decode()
              except urllib.error.URLError as error:
                  return 0, type(error.reason).__name__
          def custom(event, context):
              mode, kind = event['ResourceProperties']['Mode'], event['RequestType']
              if kind == 'Create' and mode == 'slow':
                  time.sleep(20)
              if kind == 'Create':
                  s3.put_object(Bucket=os.environ['BUCKET'], Key='seed', Body=event['RequestId'].encode())
              elif mode != 'keep':
                  s3.delete_object(Bucket=os.environ['BUCKET'], Key='seed')
              body = {'Status': 'FAILED' if kind == 'Create' and mode == 'fail' else 'SUCCESS', 'Reason': 'seed refused', 'PhysicalResourceId': 'seed',
                      'StackId': event['StackId'], 'RequestId': event['RequestId'], 'LogicalResourceId': event['LogicalResourceId'], 'Data': {'Key': 'seed'}}
              data = json.dumps(body).encode()
              urllib.request.urlopen(urllib.request.Request(event['ResponseURL'], data=data, method='PUT', headers={'content-type': ''}))
              print('second answer', ask(event['ResponseURL'])[0])
          def handler(event, context):
              if 'RequestType' in event:
                  return custom(event, context)
              if 'httpMethod' in event:
                  route = event['path'], event['pathParameters']['proxy']
                  if route != ('/seed/', 'seed/'):
                      return {'statusCode': 404, 'body': json.dumps(route)}
                  allowed = event['headers'].get('authorization', event['headers'].get('Authorization')) == 'Bearer app'
                  key = event['path'].strip('/')
                  body = s3.get_object(Bucket=os.environ['BUCKET'], Key=key)['Body'].read().decode() if allowed else 'denied'
                  return {'statusCode': 200 if allowed else 401, 'body': body}
              target = os.environ['API'] + '/seed/'
              return [ask(target, {'Authorization': 'Bearer app'}), ask(target)] + [ask(url) for url in event['urls']]
  Seed:
    Type: Custom::Evidence
    Properties: {ServiceToken: !GetAtt App.Arn, Mode: !Ref Mode}
  Api:
    Type: AWS::ApiGateway::RestApi
    Properties: {Name: !Sub '${AWS::StackName}-api', EndpointConfiguration: {Types: [REGIONAL]}}
  Proxy:
    Type: AWS::ApiGateway::Resource
    Properties: {RestApiId: !Ref Api, ParentId: !GetAtt Api.RootResourceId, PathPart: '{proxy+}'}
  Method:
    Type: AWS::ApiGateway::Method
    Properties:
      RestApiId: !Ref Api
      ResourceId: !Ref Proxy
      HttpMethod: ANY
      AuthorizationType: NONE
      Integration: {Type: AWS_PROXY, IntegrationHttpMethod: POST, Uri: !Sub 'arn:aws:apigateway:${AWS::Region}:lambda:path/2015-03-31/functions/${App.Arn}/invocations'}
  Deployment: {Type: AWS::ApiGateway::Deployment, DependsOn: Method, Properties: {RestApiId: !Ref Api}}
  Stage: {Type: AWS::ApiGateway::Stage, Properties: {RestApiId: !Ref Api, DeploymentId: !Ref Deployment, StageName: prod}}
  Permission:
    Type: AWS::Lambda::Permission
    Properties: {Action: 'lambda:InvokeFunction', FunctionName: !Ref App, Principal: apigateway.amazonaws.com, SourceArn: !Sub 'arn:aws:execute-api:${AWS::Region}:000000000000:${Api}/*/*/*'}
Outputs:
  Key: {Value: !GetAtt Seed.Key}
  Api: {Value: !Ref Api}
'''
SLOW = Config(read_timeout=90)


def create(cfn, name, mode='seed', body=TEMPLATE):
    return cfn.create_stack(StackName=name, TemplateBody=body, Capabilities=['CAPABILITY_IAM'],
                            Parameters=[{'ParameterKey': 'Mode', 'ParameterValue': mode}])['StackId']


def settled(cfn, stack, limit=90):
    """The status and reason once the simulator is done with the stack, or None after a deletion."""
    for _ in range(limit * 4):
        found = [s for s in cfn.describe_stacks()['Stacks'] if s['StackId'] == stack]
        if not found:
            return None
        if not found[0]['StackStatus'].endswith('_IN_PROGRESS'):
            return found[0]['StackStatus'], found[0].get('StackStatusReason', '')
        time.sleep(0.25)
    raise AssertionError('the stack did not settle')


def history(cfn, stack, logical):
    events = cfn.describe_stack_events(StackName=stack)['StackEvents']
    return [(e['ResourceStatus'], e.get('ResourceStatusReason', '')) for e in reversed(events) if e['LogicalResourceId'] == logical]


def refusals(team):
    policy = {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': '*', 'Resource': '*'}, {'Effect': 'Deny', 'Action': 'lambda:InvokeFunction', 'Resource': '*'}]}
    team.control('PUT', '/_simulator/v1/iam/principals/no-invoke/policy', policy)
    limited = team.client('cloudformation')
    limited.meta.events.register('before-sign.cloudformation', lambda request, **_: request.headers.add_header('X-Simulator-Principal', 'no-invoke'))
    refused('AccessDenied', lambda: create(limited, 'denied'))
    cfn = team.client('cloudformation')
    for old, new in [('!GetAtt App.Arn, Mode', "'arn:aws:sns:us-east-1:000000000000:topic', Mode"), ("!Sub '${AWS::StackName}-evidence'}", '!GetAtt Seed.Key}')]:
        assert old in TEMPLATE
        refused('ValidationError', lambda: cfn.create_stack(StackName='invalid', TemplateBody=TEMPLATE.replace(old, new), Capabilities=['CAPABILITY_IAM']))
    refused('ValidationError', lambda: cfn.delete_stack(StackName='graded', RetainResources=['Seed']))


def oversized(cfn, functions):
    """A short template that repeats a long value is refused or rolled back, and the server lives on."""
    long = '<' * 4096
    outputs = ''.join(f"  O{i}: {{Value: !Sub '${{Seed}}${{Mode}}'}}\n" for i in range(198))
    after = '  After: {Type: Custom::Evidence, DependsOn: Seed, Properties: {ServiceToken: !GetAtt App.Arn, Mode: seed, List: [' + ','.join(['!Ref Mode'] * 4000) + ']}}\n'
    for name, body, reason in [('outputs', TEMPLATE + outputs, 'exceed 4 MiB'), ('properties', TEMPLATE.replace('Outputs:\n', after + 'Outputs:\n'), 'failed to create: After')]:
        stack = create(cfn, name, long, body)
        status, said = settled(cfn, stack)
        assert status == 'ROLLBACK_COMPLETE' and reason in said, (status, said)
        cfn.delete_stack(StackName=name)
        assert settled(cfn, stack) is None
    assert '192 KiB' in history(cfn, stack, 'After')[-1][1]
    native = "Parameters: {Mode: {Type: String}}\nResources: {Data: {Type: AWS::S3::Bucket}}\nOutputs:\n"
    outputs = outputs.replace('${Seed}', '${Data}')
    refused('ValidationError', lambda: create(cfn, 'native', long, native + outputs))
    refused('ValidationError', lambda: create(cfn, 'native', long + '<', native + '  One: {Value: !Ref Data}\n'))
    create(cfn, 'native', '<', native + outputs)
    cfn.delete_stack(StackName='native')
    assert [x['FunctionName'] for x in functions.list_functions()['Functions']] == ['graded-app']


def versioned_history(team):
    """Use the same names in a second team. Only its own function's history may disappear."""
    body = TEMPLATE.replace('Properties: {BucketName:', 'Properties: {VersioningConfiguration: {Status: Enabled}, BucketName:')
    cfn, s3 = team.client('cloudformation'), team.client('s3')
    stack = create(cfn, 'graded', body=body)
    assert settled(cfn, stack) == ('CREATE_COMPLETE', '')
    bucket = 'graded-evidence'
    seed = s3.get_object(Bucket=bucket, Key='seed')
    assert seed['Body'].read() and seed['VersionId'] != 'null'
    foreign = s3.put_object(Bucket=bucket, Key='manual', Body=b'keep')['VersionId']
    marker = s3.delete_object(Bucket=bucket, Key='manual')['VersionId']
    team.stop()
    team.start()
    cfn, s3 = team.client('cloudformation'), team.client('s3')

    # A successful Delete callback only hides the seed. An unrelated version
    # or even just its delete marker must prevent the entire native removal.
    cfn.delete_stack(StackName=stack)
    assert settled(cfn, stack)[0] == 'DELETE_FAILED'
    assert history(cfn, stack, 'Seed')[-1] == ('DELETE_COMPLETE', '')
    saved = s3.list_object_versions(Bucket=bucket)
    assert {(v['Key'], v['VersionId']) for v in saved['Versions']} == {('seed', seed['VersionId']), ('manual', foreign)}
    assert s3.get_object(Bucket=bucket, Key='manual', VersionId=foreign)['Body'].read() == b'keep'
    assert sorted(m['Key'] for m in saved['DeleteMarkers']) == ['manual', 'seed']
    assert next(m['VersionId'] for m in saved['DeleteMarkers'] if m['Key'] == 'manual') == marker
    s3.delete_object(Bucket=bucket, Key='manual', VersionId=foreign)
    cfn.delete_stack(StackName=stack)
    assert settled(cfn, stack)[0] == 'DELETE_FAILED'
    assert s3.list_object_versions(Bucket=bucket)['DeleteMarkers'] == saved['DeleteMarkers']
    s3.delete_object(Bucket=bucket, Key='manual', VersionId=marker)
    cfn.delete_stack(StackName=stack)
    result = settled(cfn, stack)
    assert result is None, result
    assert [s for s, _ in history(cfn, stack, 'Seed')].count('DELETE_IN_PROGRESS') == 1
    assert s3.list_buckets()['Buckets'] == []

    # A failed Create has already written its seed. Rollback must reconcile
    # both the seed and the marker written by the compensating Delete.
    failed = create(cfn, 'failed', 'fail', body)
    status, reason = settled(cfn, failed)
    assert status == 'ROLLBACK_COMPLETE' and 'failed to create: Seed' in reason, (status, reason)
    events = history(cfn, failed, 'Seed')
    assert events[1] == ('CREATE_FAILED', 'The function answered FAILED: seed refused') and events[-1] == ('DELETE_COMPLETE', '')
    cfn.delete_stack(StackName=failed)
    assert settled(cfn, failed) is None and s3.list_buckets()['Buckets'] == []


def run():
    with tempfile.TemporaryDirectory() as one, tempfile.TemporaryDirectory() as two:
        a, b = Team(one), Team(two)
        try:
            a.start()
            b.start()
            cfn, s3, functions = a.client('cloudformation'), a.client('s3'), a.client('lambda', config=SLOW)
            stack = create(cfn, 'graded')
            assert settled(cfn, stack) == ('CREATE_COMPLETE', ''), history(cfn, stack, 'Seed')
            outputs = {o['OutputKey']: o['OutputValue'] for o in cfn.describe_stacks(StackName='graded')['Stacks'][0]['Outputs']}
            seed = s3.get_object(Bucket='graded-evidence', Key='seed')['Body'].read().decode()
            assert outputs['Key'] == 'seed' and seed

            urls = [a.endpoint + '/_simulator/v1/capabilities', 'https://example.com/', 'http://169.254.169.254/latest/meta-data/',
                    'https://abcdefghij.execute-api.us-east-1.amazonaws.com/prod/seed']

            def grade(_):
                answer = functions.invoke(FunctionName='graded-app', Payload=json.dumps({'urls': urls}))
                return json.loads(answer['Payload'].read())
            with ThreadPoolExecutor(2) as graders:  # as many as there are ordinary sandboxes
                for result in graders.map(grade, range(2)):
                    assert result == [[200, seed], [401, 'denied']] + [[0, 'ConnectionRefusedError']] * 4, result
            refusals(a)
            other = b.client('cloudformation')
            assert other.describe_stacks()['Stacks'] == [] and b.client('s3').list_buckets()['Buckets'] == []
            refused('ValidationError', lambda: other.delete_stack(StackName='graded'))
            versioned_history(b)

            failed = create(cfn, 'failed', 'fail')
            assert settled(cfn, failed)[0] == 'ROLLBACK_COMPLETE'
            assert history(cfn, failed, 'Seed')[1:] == [('CREATE_FAILED', 'The function answered FAILED: seed refused'), ('DELETE_IN_PROGRESS', ''), ('DELETE_COMPLETE', '')]
            assert [x['FunctionName'] for x in functions.list_functions()['Functions']] == ['graded-app']

            oversized(cfn, functions)

            # Nobody gets a request, so there is nothing to delete.
            missing = create(cfn, 'missing', body=TEMPLATE.replace('!GetAtt App.Arn, Mode', "'arn:aws:lambda:us-east-1:000000000000:function:missing', Mode"))
            assert settled(cfn, missing)[0] == 'ROLLBACK_COMPLETE'
            assert history(cfn, missing, 'Seed')[1:] == [('CREATE_FAILED', 'The function of ServiceToken does not exist.')]

            # A kill in the middle of Create: the function does not run twice, and the stack rolls back.
            stopped = create(cfn, 'stopped', 'slow')
            while not history(cfn, stopped, 'Seed'):
                time.sleep(0.1)
            time.sleep(2)
            a.process.kill()
            a.process.communicate()
            a.start()
            cfn, s3, functions = a.client('cloudformation'), a.client('s3'), a.client('lambda', config=SLOW)
            assert settled(cfn, stopped)[0] == 'ROLLBACK_COMPLETE'
            assert history(cfn, stopped, 'Seed')[1] == ('CREATE_FAILED', 'The simulator stopped before the function answered.')
            assert cfn.describe_stacks(StackName='graded')['Stacks'][0]['StackStatus'] == 'CREATE_COMPLETE'
            assert s3.get_object(Bucket='graded-evidence', Key='seed')['Body'].read().decode() == seed

            # The function leaves its object, so the bucket stays until its owner empties it.
            kept = create(cfn, 'kept', 'keep')
            assert settled(cfn, kept)[0] == 'CREATE_COMPLETE'
            cfn.delete_stack(StackName='kept')
            status, reason = settled(cfn, kept)
            assert status == 'DELETE_FAILED' and 'empty it' in reason, (status, reason)
            s3.delete_object(Bucket='kept-evidence', Key='seed')
            for name, identity in [('kept', kept), ('graded', stack), ('failed', failed), ('missing', missing), ('stopped', stopped)]:
                cfn.delete_stack(StackName=name)
                assert settled(cfn, identity) is None, (name, settled(cfn, identity))
            assert [s for s, _ in history(cfn, kept, 'Seed')].count('DELETE_IN_PROGRESS') == 1
            assert s3.list_buckets()['Buckets'] == [] and functions.list_functions()['Functions'] == []
            assert a.client('apigateway').get_rest_apis()['items'] == [] and a.client('iam').list_roles()['Roles'] == []
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print(json.dumps({'customResourceLifecycle': True, 'guestHTTPOnlyToOwnStages': True, 'concurrentGraders': 2, 'restartRecovery': True, 'oversizedValuesRefused': True, 'ownedHistory': True, 'cleanup': True}))


if __name__ == '__main__':
    run()
