import { readFile } from 'node:fs/promises';
import assert from 'node:assert/strict';
import test from 'node:test';
import { checkProfile } from './profile-check.mjs';
import { Simulator } from './simulator.mjs';

const root = new URL('../../../../', import.meta.url);
const wasm = name => new URL('rust/target/wasm32-unknown-unknown/release/' + name + '.wasm', root);
const module = await readFile(process.env.TENKA_SIMULATOR_WASM ?? wasm('tenka_sim_browser'));
const operator = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('hex');
const decode = bytes => new TextDecoder().decode(bytes);

const template = `
Resources:
  ServiceRole:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument:
        Version: '2012-10-17'
        Statement:
          - Effect: Allow
            Principal: {Service: lambda.amazonaws.com}
            Action: sts:AssumeRole
  Echo:
    Type: AWS::Lambda::Function
    Properties:
      Role: !GetAtt ServiceRole.Arn
      Runtime: python3.12
      Handler: index.handler
      Timeout: 10
      Code:
        ZipFile: |
          def handler(event, context):
              return {"statusCode":200,"body":"<p>"+event["httpMethod"]+"</p>"}
  Api:
    Type: AWS::ApiGateway::RestApi
    Properties:
      Name: sample
      EndpointConfiguration: {Types: [REGIONAL]}
  Read:
    Type: AWS::ApiGateway::Method
    Properties:
      AuthorizationType: NONE
      HttpMethod: GET
      ResourceId: !GetAtt Api.RootResourceId
      RestApiId: !Ref Api
      Integration:
        Type: AWS_PROXY
        IntegrationHttpMethod: POST
        Uri: !Sub 'arn:aws:apigateway:\${AWS::Region}:lambda:path/2015-03-31/functions/\${Echo.Arn}/invocations'
  Deploy:
    Type: AWS::ApiGateway::Deployment
    DependsOn: Read
    Properties: {RestApiId: !Ref Api}
  Stage:
    Type: AWS::ApiGateway::Stage
    Properties:
      StageName: demo
      RestApiId: !Ref Api
      DeploymentId: !Ref Deploy
  Grant:
    Type: AWS::Lambda::Permission
    Properties:
      FunctionName: !Ref Echo
      Action: lambda:InvokeFunction
      Principal: apigateway.amazonaws.com
      SourceArn: !Sub 'arn:aws:execute-api:\${AWS::Region}:\${AWS::AccountId}:\${Api}/demo/GET/'
Outputs:
  Endpoint:
    Value: !Ref Api
`;

test('deploy, invoke and remove a local REST stack in one worker', async t => {
  const loads = [];
  const sim = await Simulator.create({module, operator, python: {
    host: async () => WebAssembly.compile(await readFile(process.env.TENKA_PYTHON_HOST ?? wasm('tenka_sim_python'))),
    read: name => {
      loads.push(name);
      return readFile(new URL('rust/target/browser-python/' + name, root));
    },
  }});
  t.after(() => sim.close());
  async function call(request, expected, body = '', service = 'cloudformation') {
    const fields = [request, 'host:127.0.0.1', 'x-simulator-token:' + operator];
    if (body) fields.push('content-type:application/x-www-form-urlencoded',
      'x-simulator-service:' + service, 'x-simulator-region:us-east-1');
    const result = await sim.handle(new TextEncoder().encode([...fields, '', body].join('\n')));
    assert.equal(result.status, expected, decode(result.body).slice(0, 180));
    return decode(result.body);
  }
  checkProfile('aws-cloudformation', JSON.parse(await call('GET /_simulator/v1/capabilities', 200)).services);
  const stack = (Action, expected, more = {}) => call('POST /', expected, new URLSearchParams({
    Action, StackName:'TestStack', Version:'2010-05-15', ...more,
  }).toString());
  const create = TemplateBody => ({TemplateBody, 'Capabilities.member.1':'CAPABILITY_IAM'});
  assert.match(await stack('CreateStack', 400, create(template.replace('AWS::Lambda::Permission', 'AWS::S3::Bucket'))), /AWS::S3::Bucket/);
  await stack('CreateStack', 200, create(template.replace('/demo/GET/', '/other/GET/')));
  const deniedId = (await stack('DescribeStacks', 200)).match(/<OutputValue>([a-z0-9]+)</)?.[1];
  assert.ok(deniedId);
  await call('GET /_simulator/providers/aws/_execute-api/us-east-1/' + deniedId + '/demo/', 502);
  await stack('DeleteStack', 200);
  await stack('CreateStack', 200, create(template));
  assert.match(await call('POST /', 200, 'Action=ListRoles&Version=2010-05-08', 'iam'), /<ListRolesResponse/);
  const status = await stack('DescribeStacks', 200);
  assert.match(status, /<StackStatus>CREATE_COMPLETE/);
  const id = status.match(/<OutputValue>([a-z0-9]+)</)?.[1];
  assert.ok(id);
  const page = 'GET /_simulator/providers/aws/_execute-api/us-east-1/' + id + '/demo/';
  assert.deepEqual(loads, []);
  assert.equal(await call(page, 200), '<p>GET</p>');
  await stack('DeleteStack', 200);
  await stack('DescribeStacks', 400);
  await call(page, 404);
});
