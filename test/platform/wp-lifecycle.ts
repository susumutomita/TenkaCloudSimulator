/**
 * The original wp2shell-friday-night-patch from import to cleanup, on two actual
 * team processes and the platform's own deployment and multi-flag scoring code.
 *
 * It reports what the original problem needs and does not get, and then exits with
 * status 1: a run that had to replace anything is never a pass. The original
 * files are read from a reviewed checkout, pinned by hash and never copied here.
 * Flags are compared in memory and never printed. No request leaves the machine.
 */
import { strict as assert } from 'node:assert';
import { execFileSync, spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { openHost, type Team } from './wp-lifecycle-host';
import { Lifecycle, ownedHistory } from './wp-lifecycle-report.mjs';

const platform = process.env.TENKACLOUD_ROOT, challenges = process.env.CHALLENGE_ROOT;
assert(platform && challenges, 'Set TENKACLOUD_ROOT and CHALLENGE_ROOT to reviewed local checkouts.');
console.log = console.info = console.error; // The platform traces to stdout, which is for the report.

const PROBLEM = 'wp2shell-friday-night-patch';
const PLATFORM = 'f99b3d9a00076a2a5e97f1d4d9b0b20a7e02245c';
const PINS: Record<string, string> = {
  [join(challenges, 'challenges', PROBLEM, 'template.yaml')]: 'ea46aa2c816117f3be7d81330f3dbbda28113b9feb14f4c8ce812aec7574f56f',
  [join(challenges, 'challenges', PROBLEM, 'metadata.json')]: '603ad03dfc7dea634886898893e1d39b5bb7930dc5362d190da1d096ba7a5d92',
};
const digest = (data: string | Buffer) => createHash('sha256').update(data).digest('hex');
const module = (name: string) => import(join(platform, 'node_modules', name));
const { CloudFormationClient, DescribeStacksCommand } = await module('@aws-sdk/client-cloudformation');
const { SSMClient, PutParameterCommand, DescribeParametersCommand } = await module('@aws-sdk/client-ssm');
const { S3Client, GetObjectCommand, PutObjectCommand, DeleteObjectCommand, ListObjectVersionsCommand, ListBucketsCommand } = await module('@aws-sdk/client-s3');
const { LambdaClient, InvokeCommand, GetFunctionConfigurationCommand, ListFunctionsCommand } = await module('@aws-sdk/client-lambda');
const { WAFV2Client, GetWebACLCommand, UpdateWebACLCommand, ListWebACLsCommand } = await module('@aws-sdk/client-wafv2');
const yaml = await module('yaml');
// A warning would quote the line of the original.
const parse = (text: string) => yaml.parse(text, { logLevel: 'error' });

const metadataText = readFileSync(join(challenges, 'challenges', PROBLEM, 'metadata.json'), 'utf8');
const metadata = JSON.parse(metadataText);
const flags: { id: string; flagOutputKey: string; points: number; wrongAnswerPenalty?: number }[] = metadata.scoring.flags;
const FOUND = 'timeline-iocs'; // Read in the evidence. Every other flag is earned from the grader.
const report = new Lifecycle([
  'sources', 'import', 'host', 'deploy', 'isolation', 'unsolved', ...flags.map(flag => `flag:${flag.id}`),
  'wrong-answer', 'cross-team-answer', 'duplicate-answer', 'score', 'unowned-history', 'cleanup',
]);

const directory = mkdtempSync(join(tmpdir(), 'simulator-wp-'));
const processes: ReturnType<typeof spawn>[] = [], clients: any[] = [];
const runtimes = new Map<string, { endpoint: string; token: string }>();
let host: Awaited<ReturnType<typeof openHost>> | undefined;
let stage = 'sources';

function client(Type: any, account: string, token: string, more = {}) {
  const made = new Type({ region: 'ap-northeast-1', endpoint: runtimes.get(account)!.endpoint, maxAttempts: 1, credentials: { accessKeyId: 'TCSIMLOCAL', secretAccessKey: 'dummy' }, ...more });
  made.middlewareStack.add((next: any) => (args: any) => { args.request.headers['x-simulator-token'] = token; return next(args); }, { step: 'build', name: 'localToken' });
  clients.push(made);
  return made;
}
/** The AWS clients that act in one account with one local identity. */
function identity(account: string, token: string) {
  const s3 = client(S3Client, account, token, { forcePathStyle: true });
  return {
    token, s3, cfn: client(CloudFormationClient, account, token), ssm: client(SSMClient, account, token),
    lambda: client(LambdaClient, account, token), waf: client(WAFV2Client, account, token),
    fetch: (path: string, init: any = {}) => fetch(runtimes.get(account)!.endpoint + path, { ...init, headers: { 'x-simulator-token': token, ...init.headers } }),
  };
}
type Identity = ReturnType<typeof identity>;

async function startSimulator(account: string) {
  const tokenFile = join(directory, `${account}.token`);
  const child = spawn(process.env.SIMULATOR_BINARY ?? resolve('dist/tenkacloud-simulator'), ['--listen', '127.0.0.1:0', '--state', join(directory, `${account}.sqlite`), '--token-file', tokenFile], { stdio: ['ignore', 'pipe', 'pipe'] });
  processes.push(child);
  let output = '', errors = '';
  child.stdout!.on('data', data => { output += data; });
  child.stderr!.on('data', data => { errors += data; });
  for (const deadline = Date.now() + 60_000; Date.now() < deadline; await Bun.sleep(25)) {
    const endpoint = output.match(/Console (http:\/\/127\.0\.0\.1:\d+)/)?.[1];
    if (endpoint && existsSync(tokenFile)) {
      runtimes.set(account, { endpoint, token: readFileSync(tokenFile, 'utf8').trim() });
      return;
    }
    if (child.exitCode !== null) throw new Error(`Simulator exited: ${errors}`);
  }
  throw new Error('Simulator did not start');
}

async function settled(describe: () => Promise<any>) {
  for (const deadline = Date.now() + 240_000; Date.now() < deadline; await Bun.sleep(500)) {
    const stack = await describe();
    if (!stack.StackStatus.endsWith('_IN_PROGRESS')) return stack;
  }
  throw new Error('The stack did not settle.');
}

async function grade(participant: Identity, name: string, check: string): Promise<{ ready: boolean; flag?: string }> {
  const answer = await participant.lambda.send(new InvokeCommand({ FunctionName: name, Payload: JSON.stringify({ action: 'grade', check }) }));
  const result = JSON.parse(Buffer.from(answer.Payload).toString());
  if (answer.FunctionError) throw new Error(`The grader failed on ${check}: ${result.errorType}`);
  return JSON.parse(result.body);
}

/** What the participant changes. The problem's public README explains why. */
async function remediate(participant: Identity, prefix: string, outputs: Record<string, string>) {
  const settings = {
    'config/route-isolation': 'true', 'config/parameterized-queries': 'true', 'config/salt-version': '1',
    'data/rogue-admin-present': 'false', 'data/persistence-marker-present': 'false', 'site/theme-functions': outputs.ThemeFunctionsBaseline,
  };
  for (const [name, Value] of Object.entries(settings))
    await participant.ssm.send(new PutParameterCommand({ Name: `/${prefix}/${name}`, Value, Overwrite: true }));
  // Ref of a web ACL is name|id|scope.
  const target = { Name: outputs.WebAclName, Id: outputs.WebAclId.split('|')[1], Scope: 'REGIONAL' };
  const { WebACL: acl, LockToken } = await participant.waf.send(new GetWebACLCommand(target));
  await participant.waf.send(new UpdateWebACLCommand({
    ...target, LockToken, Description: acl.Description, DefaultAction: acl.DefaultAction, VisibilityConfig: acl.VisibilityConfig,
    Rules: acl.Rules.map((rule: any) => ({ ...rule, Action: { Block: {} } })),
  }));
}

/** Deletes the stack, and the history of its bucket only when the stack made all of it. */
async function tearDown(operator: Identity, team: Team, stackId: string, bucket: string, created: any[]) {
  await host!.destroy(team, stackId);
  let stack = await settled(() => host!.deletion(team, stackId));
  if (stack.StackStatus === 'DELETE_FAILED') {
    const history = ownedHistory(created, await operator.s3.send(new ListObjectVersionsCommand({ Bucket: bucket })));
    if (history.unowned.length) return { status: stack.StackStatus, unowned: history.unowned };
    for (const entry of history.owned) await operator.s3.send(new DeleteObjectCommand({ Bucket: bucket, ...entry }));
    await host!.destroy(team, stackId);
    stack = await settled(() => host!.deletion(team, stackId));
  }
  return { status: stack.StackStatus, reason: stack.StackStatusReason, unowned: [] };
}

async function leftovers(operator: Identity) {
  const names = async (path: string, pattern: RegExp, init?: any) => {
    const response = await operator.fetch(path, init);
    assert(response.ok, `Listing what is left failed with ${response.status}`);
    return [...(await response.text()).matchAll(pattern)].map(match => match[1]);
  };
  return {
    buckets: (await operator.s3.send(new ListBucketsCommand({}))).Buckets?.length ?? 0,
    functions: (await operator.lambda.send(new ListFunctionsCommand({}))).Functions.length,
    parameters: (await operator.ssm.send(new DescribeParametersCommand({}))).Parameters.length,
    webACLs: (await operator.waf.send(new ListWebACLsCommand({ Scope: 'REGIONAL' }))).WebACLs.length,
    roles: (await names('/', /<RoleName>([^<]+)/g, { method: 'POST', headers: { 'content-type': 'application/x-www-form-urlencoded', 'x-simulator-service': 'iam' }, body: 'Action=ListRoles&Version=2010-05-08' })).length,
    apis: (await names('/restapis', /"id":"([^"]+)/g, { headers: { 'x-simulator-service': 'apigateway', 'x-simulator-region': 'ap-northeast-1' } })).length,
  };
}

try {
  for (const [file, pin] of Object.entries(PINS)) assert.equal(digest(readFileSync(file)), pin, `${file} is not the reviewed original`);
  assert.equal(execFileSync('git', ['-C', platform, 'rev-parse', 'HEAD'], { encoding: 'utf8' }).trim(), PLATFORM, 'The platform is not the reviewed commit');
  execFileSync('git', ['-C', platform, 'diff', '--quiet', 'HEAD']);
  report.pass('sources', { platform: PLATFORM, template: Object.values(PINS)[0], metadata: Object.values(PINS)[1] });

  stage = 'import';
  const { downloadCatalog } = await import(join(platform, 'scripts/problem-pack/downloaded-catalog.ts'));
  const { selectedCatalogSnapshots } = await import(join(platform, 'scripts/problem-pack/catalog-read.ts'));
  downloadCatalog(directory, { schemaVersion: 1, sources: [{ path: resolve(challenges) }] });
  const [{ problemRoot }] = selectedCatalogSnapshots(directory);
  const template = readFileSync(join(problemRoot, 'challenges', PROBLEM, 'template.yaml'), 'utf8');
  assert.equal(digest(template), Object.values(PINS)[0], 'The sealed snapshot changed the template');
  report.pass('import');

  stage = 'host';
  const { cloudFormationCatalog } = await import(join(platform, 'scripts/local-host/cloudformation-engine.ts'));
  const offered = cloudFormationCatalog(directory).map((problem: any) => problem.problemId);
  if (offered.includes(PROBLEM)) report.pass('host');
  else report.missing('host', 'the pinned local host offers this problem and scores multi-flag cloud problems', { offered });

  stage = 'deploy';
  // One name in two accounts: every resource name is the same in both processes.
  const teams: Team[] = [['111111111111', 'first'], ['222222222222', 'second']].map(([account, key]) => ({ name: 'same-name', account, jobId: `local-job-${key}-0001`, loginKey: `local-login-key-${key}` }));
  await Promise.all(teams.map(team => startSimulator(team.account)));
  const operators = new Map(teams.map(team => [team.account, identity(team.account, runtimes.get(team.account)!.token)]));
  host = await openHost(platform, PROBLEM, metadata, (account, region, command) => {
    assert.equal(region, 'ap-northeast-1');
    return operators.get(account)!.cfn.send(command);
  });
  const operator = (team: Team) => operators.get(team.account)!;
  for (const team of teams) await host.register(team);
  // Everything below a refusal runs with one named replacement in memory, to find what else is missing.
  let body = template, settings = metadataText, first = '';
  while (!first) {
    try {
      first = await host.deploy(teams[0], body, settings);
    } catch (error: any) {
      const { Description, Parameters } = parse(template);
      const [, unset] = error.message.match(/^parameter (\w+): missing required value$/) ?? [];
      if (error.name !== 'ValidationError') throw error;
      if (body === template && error.message.startsWith('Description ')) {
        report.missing('deploy', 'a template Description of at most 1024 bytes, the CloudFormation quota', { bytes: Buffer.byteLength(Description), error: error.message });
        const [block] = template.match(/^Description:[^\n]*\n(?:[ \t][^\n]*\n|\n)+/m)!;
        body = template.replace(block, () => `Description: ${JSON.stringify(Description.slice(0, 1000))}\n\n`);
        assert.deepEqual({ ...parse(body), Description }, parse(template), 'The shortened copy differs in more than the Description');
      } else if (settings === metadataText && unset && Parameters[unset].NoEcho) {
        report.missing('deploy', `a value for the template parameter ${unset} in cfnParameters of metadata.json`, { cfnParameters: metadata.cfnParameters ?? null, error: error.message });
        settings = JSON.stringify({ ...metadata, cfnParameters: { ...metadata.cfnParameters, [unset]: '__RANDOM_PASSWORD__' } });
      } else throw error;
    }
  }
  const stackIds = [first, await host.deploy(teams[1], body, settings)];
  const stacks = await Promise.all(teams.map(async (team, index) => {
    const stack = await settled(async () => (await operator(team).cfn.send(new DescribeStacksCommand({ StackName: stackIds[index] }))).Stacks[0]);
    assert.equal(stack.StackStatus, 'CREATE_COMPLETE', stack.StackStatusReason);
    await host!.deployed(team, stackIds[index], stack.Outputs);
    const outputs: Record<string, string> = Object.fromEntries(stack.Outputs.map((output: any) => [output.OutputKey, output.OutputValue]));
    const created = (await operator(team).s3.send(new ListObjectVersionsCommand({ Bucket: outputs.EvidenceBucketName }))).Versions;
    assert.equal(created?.length, 1, 'The custom resource did not store exactly one evidence object');
    const access = await operator(team).fetch('/_simulator/v1/access', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ Principal: outputs.ParticipantViewerRoleArn.split('/').at(-1) }) });
    assert.equal(access.status, 200);
    return { outputs, created, participant: identity(team.account, (await access.json()).AccessToken) };
  }));
  assert.equal(stacks[0].outputs.EvidenceBucketName, stacks[1].outputs.EvidenceBucketName);
  report.pass('deploy');

  stage = 'isolation';
  for (const [index, { participant, outputs }] of stacks.entries()) {
    const other = runtimes.get(teams[1 - index].account)!;
    for (const token of [participant.token, operator(teams[index]).token])
      assert.equal((await fetch(`${other.endpoint}/_simulator/v1/capabilities`, { headers: { 'x-simulator-token': token } })).status, 401);
    // Both would show what the answers are derived from.
    await assert.rejects(participant.cfn.send(new DescribeStacksCommand({ StackName: stackIds[index] })), (error: any) => error.$metadata?.httpStatusCode === 403);
    await assert.rejects(participant.lambda.send(new GetFunctionConfigurationCommand({ FunctionName: outputs.AppFunctionName })), (error: any) => error.$metadata?.httpStatusCode === 403);
  }
  // Compared like this so that a failure does not print them.
  for (const flag of flags) assert(stacks[0].outputs[flag.flagOutputKey] !== stacks[1].outputs[flag.flagOutputKey], `Both teams have the same answer to ${flag.id}`);
  report.pass('isolation');

  stage = 'unsolved';
  // The grader says no before anything is repaired, except that the evidence is intact and the site is up.
  const passive = ['evidence-preservation', 'uptime-and-legit-traffic'];
  for (const { participant, outputs } of stacks)
    for (const { id } of flags)
      if (id !== FOUND && !passive.includes(id)) assert.equal((await grade(participant, outputs.AppFunctionName, id)).ready, false, `${id} was ready before the repair`);
  report.pass('unsolved');

  stage = `flag:${FOUND}`;
  const answers = await Promise.all(stacks.map(async ({ participant, outputs }) => {
    const evidence = await participant.s3.send(new GetObjectCommand({ Bucket: outputs.EvidenceBucketName, Key: 'incident-log.json' }));
    return { [FOUND]: JSON.parse(await evidence.Body.transformToString()).audit_token } as Record<string, string>;
  }));
  report.pass(stage);
  await Promise.all(stacks.map(({ participant, outputs }) => remediate(participant, outputs.NamePrefix, outputs)));
  for (const { id } of flags) {
    if (id === FOUND) continue;
    stage = `flag:${id}`;
    const seconds: number[] = [], ready: boolean[] = [], errors: string[] = [];
    for (const [index, { participant, outputs }] of stacks.entries()) {
      const started = Date.now();
      const answer = await grade(participant, outputs.AppFunctionName, id).catch((error: Error) => { errors.push(error.message); return undefined; });
      seconds.push((Date.now() - started) / 1000);
      ready.push(answer?.ready === true);
      if (answer?.ready) answers[index][id] = answer.flag!;
    }
    if (ready.every(Boolean)) {
      report.pass(stage, { seconds });
      continue;
    }
    const [api] = stacks[0].outputs.ApiInvokeUrl.match(/(?<=\/\/)[a-z0-9]+/)!;
    const site = Object.fromEntries(await Promise.all(['/wp-json/', '/wp-json/wp/v2/posts'].map(async path =>
      [path, (await operator(teams[0]).fetch(`/_simulator/providers/aws/_execute-api/ap-northeast-1/${api}/prod${path}`)).status])));
    // Only a grader that ran says anything about the path that it asked for.
    if (!errors.length && id === 'uptime-and-legit-traffic' && site['/wp-json/'] === 404 && site['/wp-json/wp/v2/posts'] === 200)
      report.missing(stage, 'the trailing slash of a request path in pathParameters of a {proxy+} route', { site, errors, seconds });
    else report.fail(stage, `not ready: ${JSON.stringify({ ready, site, errors, seconds })}`);
  }

  stage = 'wrong-answer';
  const penalty = (id: string) => flags.find(flag => flag.id === id)!.wrongAnswerPenalty ?? 0;
  const [blue, green] = teams;
  const sample = flags.find(flag => flag.id !== FOUND && answers[0][flag.id] && answers[1][flag.id])!.id;
  assert.equal((await host.submit(blue.loginKey, answers[0][FOUND], FOUND)).kind, 'ok');
  assert.deepEqual([(await host.submit(blue.loginKey, 'not the answer', sample)).kind, (await host.submit(blue.loginKey, answers[0][FOUND], sample)).kind], ['wrong', 'wrong']);
  assert.equal((await host.submit(blue.loginKey, answers[0][sample], 'no-such-flag')).kind, 'unknown_flag');
  assert.equal((await host.submit('nobody', answers[0][sample], sample)).kind, 'unauthorized');
  report.pass(stage);

  stage = 'cross-team-answer';
  assert.equal((await host.submit(blue.loginKey, answers[1][sample], sample)).kind, 'wrong');
  report.pass(stage);

  stage = 'duplicate-answer';
  const simultaneous = await Promise.all(Array.from({ length: 8 }, () => host!.submit(blue.loginKey, answers[0][sample], sample)));
  assert.deepEqual(simultaneous.map(answer => answer.kind).sort(), [...Array(7).fill('already_scored'), 'ok']);
  assert.equal((await host.submit(blue.loginKey, 'not the answer', sample)).kind, 'already_scored');
  report.pass(stage);

  stage = 'score';
  const scores = [];
  for (const [index, team] of teams.entries()) {
    for (const flag of flags) if (answers[index][flag.id]) await host.submit(team.loginKey, answers[index][flag.id], flag.id);
    const earned = flags.filter(flag => answers[index][flag.id]).reduce((sum, flag) => sum + flag.points, 0);
    const { total, events } = await host.score(team);
    const wrong = index === 0 ? 3 : 0;
    assert.equal(total, earned - wrong * penalty(sample));
    assert.equal(events.length, Object.keys(answers[index]).length + wrong);
    scores.push(total);
  }
  const full = flags.reduce((sum, flag) => sum + flag.points, 0);
  assert.equal(full, 300);
  if (scores[1] === full) report.pass(stage, { scores, full });
  else report.fail(stage, `${JSON.stringify(scores)} of ${full} points`);

  stage = 'unowned-history';
  const { EvidenceBucketName: bucket } = stacks[1].outputs;
  const { VersionId } = await operator(green).s3.send(new PutObjectCommand({ Bucket: bucket, Key: 'somebody-elses-notes.txt', Body: 'local' }));
  const refused = await tearDown(operator(green), green, stackIds[1], bucket, stacks[1].created);
  assert.deepEqual(refused, { status: 'DELETE_FAILED', unowned: [{ Key: 'somebody-elses-notes.txt', VersionId }] });
  const kept = await operator(green).s3.send(new ListObjectVersionsCommand({ Bucket: bucket }));
  assert.deepEqual([kept.Versions.length, kept.DeleteMarkers.length], [2, 1], 'A refused cleanup removed history');
  await operator(green).s3.send(new DeleteObjectCommand({ Bucket: bucket, Key: 'somebody-elses-notes.txt', VersionId }));
  report.pass(stage);

  stage = 'cleanup';
  for (const [index, team] of teams.entries()) {
    const { status, reason, unowned } = await tearDown(operator(team), team, stackIds[index], stacks[index].outputs.EvidenceBucketName, stacks[index].created);
    assert.equal(status, 'DELETE_COMPLETE', reason ?? JSON.stringify(unowned));
    await host.destroyed(team);
    assert.deepEqual(await leftovers(operator(team)), { buckets: 0, functions: 0, parameters: 0, webACLs: 0, roles: 0, apis: 0 });
  }
  report.pass(stage);
} catch (error: any) {
  report.fail(stage, String(error?.message ?? error).slice(0, 2000));
  if (process.env.WP_LIFECYCLE_TRACE) console.error(error);
} finally {
  host?.close();
  for (const each of clients) each.destroy();
  for (const child of processes) child.kill();
  await Promise.all(processes.map(child => child.exitCode !== null || child.signalCode !== null ? undefined : new Promise<void>(done => child.once('exit', () => done()))));
  rmSync(directory, { recursive: true, force: true });
}
const result = report.result();
process.stdout.write(JSON.stringify({ problem: PROBLEM, ...result }, null, 2) + '\n');
process.exitCode = result.complete ? 0 : 1;
