/**
 * The unchanged crypto-battle from import to cleanup, on two actual team processes,
 * the platform's own deployment, coordination and score code, and the Battle's own
 * game: once with the optional score-item environment off, once with it on.
 *
 * An operator may set `cfnParameters` of metadata.json (OPERATOR.md of the Battle).
 * This script sets ScoreStealEnabled and ScoreStealKey in memory for the second run;
 * no original file is changed or copied here. Answers are computed from what the
 * team itself can see: its projection of the match, and its own Parameter Store
 * value. Time is the clock argument of the platform's handlers. Receipts, keys and
 * tokens are compared in memory and never printed. No request leaves the machine.
 */
import { strict as assert } from 'node:assert';
import { execFileSync, spawn } from 'node:child_process';
import { createHash, randomInt } from 'node:crypto';
import { existsSync, mkdtempSync, readFileSync, rmSync, symlinkSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { openHost, type Match, type Team } from './crypto-lifecycle-host';
import { Lifecycle } from './wp-lifecycle-report.mjs';

const platform = process.env.TENKACLOUD_ROOT, challenges = process.env.CHALLENGE_ROOT;
assert(platform && challenges, 'Set TENKACLOUD_ROOT and CHALLENGE_ROOT to reviewed local checkouts.');
console.log = console.info = console.error; // The platform traces to stdout, which is for the report.

const PROBLEM = 'crypto-battle';
const PLATFORM = 'f99b3d9a00076a2a5e97f1d4d9b0b20a7e02245c';
const BATTLE = 'd5ebb2c1e1a288b59895d4a9dcc104e9a8e5bd99'; // The Git tree of battles/crypto-battle: template, metadata, game and plugin.
const TEMPLATE = 'fb2af9be3ba67619b80de0ad8f00dc102aaade740742aea5861c9039d8bd09e6';
const OPERATOR_KEY = '7'; // ScoreStealKey; the original default is another one.
const MINUTE = 60_000, STEP = 10_000, OFFER_AFTER = 5 * MINUTE;

const digest = (data: string | Buffer) => createHash('sha256').update(data).digest('hex');
const git = (root: string, ...args: string[]) => execFileSync('git', ['-C', root, ...args], { encoding: 'utf8' }).trim();
const module = (name: string) => import(join(platform, 'node_modules', name));
const { CloudFormationClient, DescribeStacksCommand } = await module('@aws-sdk/client-cloudformation');
const { SSMClient, GetParameterCommand, PutParameterCommand, DescribeParametersCommand } = await module('@aws-sdk/client-ssm');

const report = new Lifecycle([
  'sources', 'import', 'off:deploy', 'off:match', 'off:cleanup', 'deploy', 'isolation', 'parameter', 'match-start',
  'ordinary-orders', 'offer', 'refused-answers', 'claim', 'use', 'score', 'restart', 'cleanup',
]);
const directory = mkdtempSync(join(tmpdir(), 'simulator-crypto-'));
process.env.TMPDIR = directory; // The platform writes each plugin that it loads to a temporary file.
const clients: any[] = [];
const runtimes = new Map<string, { endpoint: string; token: string; child: ReturnType<typeof spawn> }>();
let host: Awaited<ReturnType<typeof openHost>> | undefined;
let stage = 'sources';

/** The AWS clients that act in one account with one local identity. */
function identity(account: string, token: string) {
  const { endpoint } = runtimes.get(account)!;
  const client = (Type: any) => {
    const made = new Type({ region: 'ap-northeast-1', endpoint, maxAttempts: 1, credentials: { accessKeyId: 'TCSIMLOCAL', secretAccessKey: 'dummy' } });
    made.middlewareStack.add((next: any) => (args: any) => { args.request.headers['x-simulator-token'] = token; return next(args); }, { step: 'build', name: 'localToken' });
    clients.push(made);
    return made;
  };
  return {
    token, cfn: client(CloudFormationClient), ssm: client(SSMClient),
    fetch: (path: string, init: any = {}) => fetch(endpoint + path, { ...init, headers: { 'x-simulator-token': token, ...init.headers } }),
  };
}
type Identity = ReturnType<typeof identity>;
const operator = (team: Team) => identity(team.account, runtimes.get(team.account)!.token);
/** The identity of the role that the stack made for the participant. */
async function participant(team: Team, roleArn: string) {
  const access = await operator(team).fetch('/_simulator/v1/access', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ Principal: roleArn.split('/').at(-1) }) });
  assert.equal(access.status, 200);
  return identity(team.account, (await access.json()).AccessToken);
}
const refused = (error: any) => [400, 403].includes(error.$metadata?.httpStatusCode) && /AccessDenied/.test(error.name);

async function startSimulator(account: string) {
  const tokenFile = join(directory, `${account}.token`);
  const child = spawn(process.env.SIMULATOR_BINARY ?? resolve('dist/tenkacloud-simulator'), ['--listen', '127.0.0.1:0', '--state', join(directory, `${account}.sqlite`), '--token-file', tokenFile], { stdio: ['ignore', 'pipe', 'pipe'] });
  runtimes.set(account, { endpoint: '', token: '', child });
  let output = '', errors = '';
  child.stdout!.on('data', data => { output += data; });
  child.stderr!.on('data', data => { errors += data; });
  for (const deadline = Date.now() + 60_000; Date.now() < deadline; await Bun.sleep(25)) {
    const endpoint = output.match(/Console (http:\/\/127\.0\.0\.1:\d+)/)?.[1];
    if (endpoint && existsSync(tokenFile)) return void runtimes.set(account, { endpoint, token: readFileSync(tokenFile, 'utf8').trim(), child });
    if (child.exitCode !== null) throw new Error(`Simulator exited: ${errors}`);
  }
  throw new Error(`Simulator did not start in a minute: ${output}${errors}`);
}
async function stopSimulators() {
  await Promise.all([...runtimes.values()].map(({ child }) => child.exitCode !== null || child.signalCode !== null ? undefined : new Promise<void>(done => { child.once('exit', () => done()); child.kill(); })));
}

async function settled(describe: () => Promise<any>) {
  for (const deadline = Date.now() + 240_000; Date.now() < deadline; await Bun.sleep(250)) {
    const stack = await describe();
    if (!stack.StackStatus.endsWith('_IN_PROGRESS')) return stack;
  }
  throw new Error('The stack did not settle.');
}
async function deploy(match: Match, teams: readonly Team[], template: string, metadata: string) {
  await host!.open(match, teams);
  return Promise.all(teams.map(async team => {
    const stackId = await host!.deploy(match, team, template, metadata), { cfn } = operator(team);
    const stack = await settled(async () => (await cfn.send(new DescribeStacksCommand({ StackName: stackId }))).Stacks[0]);
    assert.equal(stack.StackStatus, 'CREATE_COMPLETE', stack.StackStatusReason);
    await host!.deployed(team, stackId, stack.Outputs);
    const outputs: Record<string, string> = Object.fromEntries(stack.Outputs.map((output: any) => [output.OutputKey, output.OutputValue]));
    return { stackId, outputs, participant: await participant(team, outputs.ParticipantViewerRoleArn) };
  }));
}

/** What the stacks of this account hold. IAM ListRoles does not show the role of such a template (docs/cloudformation-rest.md); the list of principals does. */
async function resources({ cfn, ssm, fetch }: Identity) {
  const listed = await fetch('/_simulator/v1/iam/principals');
  assert(listed.ok, `Listing the principals failed with ${listed.status}`);
  return {
    stacks: (await cfn.send(new DescribeStacksCommand({}))).Stacks.length,
    parameters: (await ssm.send(new DescribeParametersCommand({}))).Parameters.length,
    roles: (await listed.json()).principals.filter((name: string) => name.startsWith('tc-')).length,
  };
}
/** Tears both teams down. The match belongs to both, so it stays until the last one is gone. */
async function tearDown(match: Match, teams: readonly Team[], nowIso: string) {
  for (const [index, team] of teams.entries()) {
    assert((await host!.version(match))! > 0, 'The match was gone before its last team');
    const stack = await settled(await host!.destroy(team));
    assert.equal(stack.StackStatus, 'DELETE_COMPLETE', stack.StackStatusReason);
    await host!.destroyed(team);
    assert.deepEqual(await resources(operator(team)), { stacks: 0, parameters: 0, roles: 0 });
    assert.equal((await host!.submit(team, { kind: 'ready' }, nowIso)).kind, 'not_configured');
    assert.equal(await host!.version(match) === undefined, index === teams.length - 1, 'The match did not end with its last team');
  }
}

try {
  assert.equal(git(platform, 'rev-parse', 'HEAD'), PLATFORM, 'The platform is not the reviewed commit');
  git(platform, 'diff', '--quiet', 'HEAD');
  assert.equal(git(challenges, 'rev-parse', `HEAD:battles/${PROBLEM}`), BATTLE, 'The Battle is not the reviewed original');
  assert.equal(git(challenges, 'status', '--porcelain', '--', `battles/${PROBLEM}`), '', 'The Battle has local changes');
  report.pass('sources', { platform: PLATFORM, battle: BATTLE, template: TEMPLATE });

  stage = 'import';
  const { downloadCatalog } = await import(join(platform, 'scripts/problem-pack/downloaded-catalog.ts'));
  const { selectedCatalogSnapshots } = await import(join(platform, 'scripts/problem-pack/catalog-read.ts'));
  downloadCatalog(directory, { schemaVersion: 1, sources: [{ path: resolve(challenges) }] });
  const [{ problemRoot }] = selectedCatalogSnapshots(directory);
  const battle = join(problemRoot, 'battles', PROBLEM);
  const template = readFileSync(join(battle, 'template.yaml'), 'utf8'), metadata = readFileSync(join(battle, 'metadata.json'), 'utf8');
  assert.equal(digest(template), TEMPLATE, 'The sealed snapshot changed the template');
  // In the platform the catalog lies below its node_modules, where the plugin finds the SDK.
  symlinkSync(join(platform, 'node_modules'), join(directory, 'node_modules'));
  const { buildClearingOp } = await import(join(battle, 'game/src/playtest.ts'));
  const { power, SCHNORR } = await import(join(battle, 'game/src/schnorr.ts'));
  const { schnorrWitness } = await import(join(battle, 'portal/schnorr-witness.ts'));
  const reopen = async () => {
    host?.close();
    host = await openHost(platform, problemRoot, PROBLEM, join(directory, 'host.sqlite'), (account, region, command) => {
      assert.equal(region, 'ap-northeast-1');
      return identity(account, runtimes.get(account)!.token).cfn.send(command);
    });
  };
  await reopen();
  report.pass('import');

  // One name in two accounts: every resource name is the same in both processes.
  const entrants = (run: string): Team[] => [['111111111111', 'first'], ['222222222222', 'second']].map(([account, key]) => ({ name: 'same-name', account, teamId: `team-${key}`, jobId: `local-job-${run}-${key}`, loginKey: `local-login-key-${run}-${key}` }));
  const schedule = (run: string): Match => {
    const start = Date.now() - 20 * MINUTE; // The run stays behind the real clock.
    return { eventId: `local-event-${run}`, startsAt: new Date(start).toISOString(), endsAt: new Date(start + 90 * MINUTE).toISOString() };
  };

  /** The participants of one match, who see their projections and nothing else of it. */
  const play = (match: Match, teams: readonly Team[]) => {
    let clock = 0, started = 0;
    const expected: Record<string, number> = Object.fromEntries(teams.map(({ teamId }) => [teamId, 0]));
    const solved: Record<string, number> = {};
    const at = () => new Date(Date.parse(match.startsAt) + clock).toISOString();
    const submit = (team: Team, op: any) => host!.submit(team, op, at());
    const view = async (team: Team): Promise<any> => {
      const seen = await host!.view(team, at());
      assert.equal(seen.kind, 'ok', `The match did not answer: ${seen.kind}`);
      return seen.projection;
    };
    /** Every team reads the same scores, and they are what the Orders promised. */
    const agree = (projection: any) => {
      for (const { teamId } of teams) assert.equal(projection.teams[teamId].score, expected[teamId], `Score of ${teamId}`);
    };
    const accepted = async (team: Team, op: any) => {
      const answer = await submit(team, op);
      assert.equal(answer.kind, 'ok', `${op.kind} was refused: ${answer.error ?? answer.kind}`);
      return answer.projection;
    };
    /** Compares the refusal alone, so that a failure does not print a projection. */
    const refuses = async (team: Team, op: any, error: string) => {
      const answer = await submit(team, op);
      assert.deepEqual([answer.kind, answer.error], ['rejected', error], `${op.kind} of ${team.teamId}`);
    };
    const item = (projection: any) => projection.myContracts.find((order: any) => order.status === 'open' && order.task.kind === 'ssm-decrypt');
    /** The next move on an Order from the team's own projection, and the points that it promises. */
    const move = (team: Team, order: any, { vault, prime }: any): [any, Record<string, number>] | undefined => {
      const id = order.id, own = (points: number) => ({ [team.teamId]: points });
      if (order.schnorr) {
        const { x, r } = schnorrWitness(order.schnorr, null, () => randomInt(SCHNORR.q)), { y, pending } = order.schnorr;
        return pending ? [{ kind: 'schnorr-response', contractId: id, z: (r + pending.e * x) % SCHNORR.q }, own(order.points)]
          : [{ kind: 'schnorr-commit', contractId: id, y, a: power(SCHNORR.g, r) }, own(0)];
      }
      const op = buildClearingOp(order, vault, prime);
      if (!op) return undefined; // A duel waits for the other team.
      if (op.kind === 'rps-commit') return [op, own(0)];
      // Both teams play the same hand, so the second opening is a draw for both.
      if (op.kind === 'rps-open') return [op, order.task.opponentOpened ? Object.fromEntries(teams.map(({ teamId }) => [teamId, order.task.drawPoints])) : own(0)];
      return [op, own(op.kind === 'leak' ? order.leakPoints : order.points)];
    };
    /** Answers every open ordinary Order of both teams. */
    const clear = async () => {
      for (let moved = true; moved;) {
        moved = false;
        for (const team of teams) {
          const projection = await view(team);
          agree(projection);
          for (const order of projection.myContracts) {
            if (order.status !== 'open' || order.task.kind === 'ssm-decrypt') continue;
            const next = move(team, order, projection);
            if (!next) continue;
            const [op, gains] = next;
            for (const [teamId, points] of Object.entries(gains)) expected[teamId] += points;
            const after = await accepted(team, op);
            agree(after);
            if (after.myContracts.find((each: any) => each.id === order.id)?.status === 'completed') solved[order.task.kind] = (solved[order.task.kind] ?? 0) + 1;
            moved = true;
            break; // The rest of this projection is older than the move.
          }
        }
      }
    };
    return {
      expected, solved, submit, view, accepted, refuses, agree, item, at,
      elapsed: () => clock - started,
      async start() {
        await host!.tick(match, at());
        assert((await host!.version(match))! > 0, 'The scoring pass did not create the match');
        clock = MINUTE;
        for (const team of teams) assert.equal((await view(team)).phase, 'waiting');
        for (const team of teams) await accepted(team, { kind: 'ready' });
        started = clock;
        for (const team of teams) assert.notEqual((await view(team)).phase, 'waiting');
      },
      /** Lets time pass and answers what arrives, until `done` or for `limit`. */
      async run(limit: number, done?: () => Promise<boolean>) {
        for (const end = clock + limit; clock < end;) {
          clock += STEP;
          if (clock % MINUTE === 0) await host!.tick(match, at());
          await clear();
          if (await done?.()) return true;
        }
        return !done;
      },
    };
  };
  type Play = ReturnType<typeof play>;
  /** The game, the official score, its ledger and both leaderboards say the same. */
  const official = async (teams: readonly Team[], game: Play) => {
    const scores: Record<string, number> = {}, points: Record<string, number[]> = {}, reasons: Record<string, number> = {};
    const ranks = Object.values(game.expected).sort((a, b) => b - a);
    for (const team of teams) {
      game.agree(await game.view(team));
      scores[team.teamId] = await host!.score(team);
      assert.equal(scores[team.teamId], game.expected[team.teamId]);
      const { kind, response } = await host!.ledger(team);
      assert.equal(kind, 'ok');
      assert(response.entries.length < 100, 'The ledger is longer than the page that was read');
      assert(response.entries.every((entry: any) => entry.source === 'coordination' && entry.problemId === PROBLEM));
      assert.equal(response.entries.reduce((sum: number, entry: any) => sum + entry.points, 0), scores[team.teamId], `Ledger of ${team.teamId}`);
      points[team.teamId] = response.entries.map((entry: any) => entry.points);
      for (const { reason } of response.entries) reasons[reason] = (reasons[reason] ?? 0) + 1;
      const board = await host!.leaderboard(team);
      assert.equal(board.kind, 'ok');
      assert.deepEqual(board.response.entries.map((entry: any) => entry.score), ranks);
      for (const entry of board.response.entries) assert.equal(entry.score, game.expected[entry.teamId]);
    }
    return { scores, points, reasons };
  };

  stage = 'off:deploy';
  const off = { match: schedule('off'), teams: entrants('off') };
  await Promise.all(off.teams.map(team => startSimulator(team.account)));
  const plain = await deploy(off.match, off.teams, template, metadata);
  for (const [index, { outputs }] of plain.entries()) {
    assert.deepEqual(Object.keys(outputs).sort(), ['CoordinationItemEnabled', 'NamePrefix', 'ParticipantViewerRoleArn']);
    assert.equal(outputs.CoordinationItemEnabled, 'false');
    assert.deepEqual(await resources(operator(off.teams[index])), { stacks: 1, parameters: 0, roles: 1 });
  }
  report.pass(stage);

  stage = 'off:match';
  const ordinary = play(off.match, off.teams);
  await ordinary.start();
  const offered = async (game: Play, teams: readonly Team[]) => (await Promise.all(teams.map(async team => game.item(await game.view(team))))).filter(Boolean).length;
  assert.equal(await ordinary.run(2 * OFFER_AFTER, async () => await offered(ordinary, off.teams) > 0), false, 'The item was offered without its environment');
  for (const team of off.teams) {
    assert.equal((await ordinary.view(team)).scoreSteal, undefined);
    for (const op of [{ kind: 'claim-steal', contractId: `${team.teamId}-c1`, nonce: '0', material: '{}', answer: 0 }, { kind: 'use-steal', nonce: '0', targetTeamId: off.teams.find(other => other !== team)!.teamId }])
      await ordinary.refuses(team, op, 'Score item is disabled');
  }
  const plainScore = await official(off.teams, ordinary);
  assert(Object.values(plainScore.scores).every(score => score > 0), 'Nobody earned a point');
  report.pass(stage, { minutes: ordinary.elapsed() / MINUTE, solved: ordinary.solved, scores: plainScore.scores });

  stage = 'off:cleanup';
  await tearDown(off.match, off.teams, ordinary.at());
  report.pass(stage);

  stage = 'deploy';
  const settings = JSON.parse(metadata);
  assert.equal(settings.cfnParameters.ScoreStealEnabled, 'false');
  assert.notEqual(settings.cfnParameters.ScoreStealKey, OPERATOR_KEY);
  const enabled = JSON.stringify({ ...settings, cfnParameters: { ...settings.cfnParameters, ScoreStealEnabled: 'true', ScoreStealKey: OPERATOR_KEY } });
  const match = schedule('on'), teams = entrants('on'), [blue, green] = teams;
  const other = (team: Team) => team === blue ? green : blue;
  const stacks = await deploy(match, teams, template, enabled);
  const stackOf = (team: Team) => stacks[teams.indexOf(team)];
  assert.equal(stacks[0].outputs.CoordinationParameterName, stacks[1].outputs.CoordinationParameterName);
  for (const [index, { outputs }] of stacks.entries()) {
    assert.equal(outputs.CoordinationItemEnabled, 'true');
    assert.deepEqual(await resources(operator(teams[index])), { stacks: 1, parameters: 1, roles: 1 });
  }
  report.pass(stage, { operatorSettings: ['ScoreStealEnabled', 'ScoreStealKey'], sameParameterName: true });

  stage = 'isolation';
  const receipts = stacks.map(({ outputs }) => JSON.parse(outputs.CoordinationPrivateItem).receipt as string);
  assert(receipts.every(receipt => /^[A-Za-z0-9]{32}$/.test(receipt)) && receipts[0] !== receipts[1], 'The receipts are not one secret per team');
  const hidden = (what: string, value: unknown) => assert(!receipts.some(receipt => JSON.stringify(value).includes(receipt)), `A receipt is visible in ${what}`);
  for (const [index, team] of teams.entries()) {
    const { stackId, participant, outputs } = stacks[index];
    for (const token of [participant.token, operator(team).token])
      assert.equal((await fetch(`${runtimes.get(other(team).account)!.endpoint}/_simulator/v1/capabilities`, { headers: { 'x-simulator-token': token } })).status, 401);
    await assert.rejects(participant.cfn.send(new DescribeStacksCommand({ StackName: stackId })), refused);
    const portal = await host!.portal(team);
    const [{ stackOutputs }] = portal.problems;
    assert.equal(stackOutputs.CoordinationParameterName, outputs.CoordinationParameterName);
    assert.equal('CoordinationPrivateItem' in stackOutputs, false, 'The portal shows the private output');
    hidden('the portal', portal);
  }
  report.pass(stage);

  stage = 'parameter';
  /** What the team copies out of its own Parameter Store. */
  const read = async (team: Team, identity: Identity): Promise<string> =>
    (await identity.ssm.send(new GetParameterCommand({ Name: stackOf(team).outputs.CoordinationParameterName }))).Parameter.Value;
  const materials = await Promise.all(teams.map(team => read(team, stackOf(team).participant)));
  for (const [index, team] of teams.entries()) {
    const { participant, outputs } = stacks[index];
    assert(materials[index] === outputs.CoordinationPrivateItem, 'The value is not the one that the stack made');
    await assert.rejects(participant.ssm.send(new PutParameterCommand({ Name: outputs.CoordinationParameterName, Value: '{}', Overwrite: true })), refused);
    assert(await read(team, operator(team)) === materials[index], 'A refused write changed the value');
  }
  report.pass(stage);

  stage = 'match-start';
  const game = play(match, teams);
  await game.start();
  for (const team of teams) {
    const projection = await game.view(team);
    assert.deepEqual([projection.scoreSteal.held, projection.scoreSteal.targets.map((target: any) => target.teamId), projection.scoreSteal.notices], [false, [other(team).teamId], []]);
    hidden('the projection', projection);
  }
  report.pass(stage);

  stage = 'ordinary-orders';
  assert.equal(await game.run(OFFER_AFTER - STEP, async () => await offered(game, teams) > 0), false, 'The item was offered before five minutes');
  const before = await official(teams, game);
  assert(Object.values(before.scores).every(score => score >= 30), 'A team did not earn an ordinary Order');
  report.pass(stage, { minutes: game.elapsed() / MINUTE, solved: { ...game.solved }, scores: before.scores });

  stage = 'offer';
  assert(await game.run(5 * MINUTE, async () => await offered(game, teams) === teams.length), 'The item was not offered to both teams');
  const orders = new Map<Team, any>();
  for (const team of teams) {
    const projection = await game.view(team), order = game.item(projection);
    assert.deepEqual([order.points, order.allowedMethods, order.task.parameterName], [0, ['item'], stackOf(team).outputs.CoordinationParameterName]);
    hidden('the projection', projection);
    orders.set(team, order);
  }
  report.pass(stage, { minutes: game.elapsed() / MINUTE });

  stage = 'refused-answers';
  const { wrongProveCost: cost } = await game.view(blue), ledger = (await official(teams, game)).points;
  assert.equal(cost, 6);
  /** What a team submits: the pasted value, and the digit that it decrypts with the key in that value. */
  const answer = (team: Team, material: string, slip = 0) => {
    const { id, task } = orders.get(team);
    return { kind: 'claim-steal', contractId: id, nonce: task.nonce, material, answer: (task.ciphertext - JSON.parse(material).key + 10 + slip) % 10 };
  };
  const material = (team: Team) => materials[teams.indexOf(team)];
  const mistakes: [Team, any][] = [[blue, answer(blue, material(green))], [blue, answer(blue, material(blue), 1)], [green, answer(green, material(blue))]];
  for (const [team, op] of mistakes) {
    // The game takes a wrong answer, charges for it and keeps the Order open.
    game.expected[team.teamId] -= cost;
    const projection = await game.accepted(team, op);
    game.agree(projection);
    assert.equal(projection.scoreSteal.held, false, 'A wrong answer acquired the item');
    assert.equal(game.item(projection)?.id, op.contractId);
  }
  const unavailable = 'Score item Order is unavailable', unused = 'No unused score item';
  await game.refuses(blue, answer(green, material(green)), unavailable); // The Order of the other team.
  const spend = async (team: Team, targetTeamId = other(team).teamId) => ({ kind: 'use-steal', nonce: (await game.view(team)).scoreSteal.nonce, targetTeamId });
  await game.refuses(blue, await spend(blue), unused);
  report.pass(stage, { wrongAnswers: mistakes.length, pointsEach: -cost });

  // The hosted route has no Idempotency-Key. The key of these moves is the nonce inside them.
  const repeated = async (team: Team, op: any, first: 'first' | 'replay', refusal: string) => {
    const stored = await host!.version(match);
    const outcomes = await Promise.all(Array.from({ length: 8 }, () => game.submit(team, op)));
    const accepted = outcomes.filter(outcome => outcome.kind === 'ok').length;
    assert.equal(accepted, first === 'first' ? 1 : 0, 'Simultaneous copies of one move counted more than once');
    // A copy that lost every race for the row is told so, and has changed nothing either.
    for (const outcome of outcomes) if (outcome.kind !== 'ok' && outcome.kind !== 'conflict') assert.deepEqual([outcome.kind, outcome.error], ['rejected', refusal]);
    if (first === 'replay') assert.equal(await host!.version(match), stored, 'A replay wrote the match');
    game.agree(await game.view(team));
    return { accepted, rejected: outcomes.filter(outcome => outcome.kind === 'rejected').length, conflict: outcomes.filter(outcome => outcome.kind === 'conflict').length };
  };

  stage = 'claim';
  const claims = { simultaneous: await repeated(blue, answer(blue, material(blue)), 'first', unavailable), replayed: {} };
  game.agree(await game.accepted(green, answer(green, material(green))));
  await game.refuses(green, answer(green, material(green)), unavailable);
  claims.replayed = await repeated(green, answer(green, material(green)), 'replay', unavailable);
  for (const team of teams) {
    const projection = await game.view(team);
    assert.deepEqual([projection.scoreSteal.held, game.item(projection)], [true, undefined]);
  }
  report.pass(stage, claims);

  stage = 'use';
  const moved = (from: Team) => Math.min(10, game.expected[from.teamId]);
  await game.refuses(blue, await spend(blue, blue.teamId), 'Choose another team with points');
  const [first, second] = [await spend(blue), await spend(green)];
  const transfers = [moved(green)];
  game.expected[blue.teamId] += transfers[0];
  game.expected[green.teamId] -= transfers[0];
  game.agree(await game.accepted(blue, first));
  await game.refuses(blue, first, unused);
  const uses = { replayed: await repeated(blue, first, 'replay', unused), simultaneous: {} };
  transfers.push(moved(blue));
  game.expected[green.teamId] += transfers[1];
  game.expected[blue.teamId] -= transfers[1];
  uses.simultaneous = await repeated(green, second, 'first', unused);
  assert.deepEqual(transfers, [10, 10]);
  report.pass(stage, { transfers, ...uses });

  stage = 'score';
  /** The ledger holds each wrong answer, the points taken and the points lost once. The platform files all of them under the reason "coordination". */
  const items = async () => {
    const { scores, points, reasons } = await official(teams, game);
    for (const team of teams) {
      const added = [...points[team.teamId]].sort((a, b) => a - b);
      for (const known of ledger[team.teamId]) assert.equal(added.splice(added.indexOf(known), 1)[0], known, 'The ledger lost an entry');
      assert.deepEqual(added, [-10, ...mistakes.filter(([wrong]) => wrong === team).map(() => -cost), 10]);
      hidden('the ledger', await host!.ledger(team));
      hidden('the leaderboard', await host!.leaderboard(team));
      const { scoreSteal } = await game.view(team);
      assert.deepEqual([scoreSteal.held, scoreSteal.notices.length, scoreSteal.targets[0].protected], [false, 2, true]);
    }
    return { scores, ledgerReasons: reasons };
  };
  report.pass(stage, { ...await items(), solved: { ...game.solved } });

  stage = 'restart';
  const stored = await host!.version(match), scores = { ...game.expected }, oldToken = stacks[0].participant.token;
  await stopSimulators();
  await reopen();
  await Promise.all(teams.map(team => startSimulator(team.account)));
  assert.equal(await host!.version(match), stored);
  assert.deepEqual((await items()).scores, scores);
  assert.equal((await identity(blue.account, oldToken).fetch('/_simulator/v1/capabilities')).status, 401);
  for (const [index, team] of teams.entries()) {
    assert(await read(team, await participant(team, stackOf(team).outputs.ParticipantViewerRoleArn)) === materials[index], 'The value did not survive the restart');
    await game.refuses(team, answer(team, material(team)), unavailable);
    await game.refuses(team, index === 0 ? first : second, unused);
  }
  await game.run(2 * MINUTE);
  const { scores: later } = await official(teams, game);
  assert(teams.every(({ teamId }) => later[teamId] > scores[teamId]), 'The match did not go on after the restart');
  report.pass(stage, { scores, twoMinutesLater: later });

  stage = 'cleanup';
  await tearDown(match, teams, game.at());
  report.pass(stage);
} catch (error: any) {
  report.fail(stage, String(error?.message ?? error).slice(0, 2000));
  if (process.env.CRYPTO_LIFECYCLE_TRACE) console.error(error);
} finally {
  host?.close();
  for (const each of clients) each.destroy();
  await stopSimulators();
  rmSync(directory, { recursive: true, force: true });
}
const result = report.result();
process.stdout.write(JSON.stringify({ problem: PROBLEM, ...result }, null, 2) + '\n');
process.exitCode = result.complete ? 0 : 1;
