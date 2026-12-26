/**
 * The parts of the pinned TenkaCloud platform that deploy, score and tear down a
 * multi-flag problem in a team's own account, imported and called as they are.
 * Replaced is only what they get injected in production too: the AWS clients, and
 * the SQL driver under the repositories, here SQLite in memory. STS is the routing
 * seam that README.md of this directory describes, not an STS implementation.
 */
import { strict as assert } from 'node:assert';
import { join } from 'node:path';
import { Database } from 'bun:sqlite';

export interface Team {
  readonly name: string;
  readonly account: string;
  readonly jobId: string;
  readonly loginKey: string;
}

export async function openHost(platform: string, problemId: string, metadata: any, send: (account: string, region: string, command: any) => Promise<any>) {
  const load = (path: string) => import(join(platform, 'infrastructure/lib/problem-deploy', path));
  const { createStackForDeployment, parseCfnParameters } = await load('handlers/cfn-deploy-handler/create-stack.ts');
  const { deleteStackForDeployment, describeDeleteStackForPoll } = await load('handlers/cfn-deploy-handler/delete-stack.ts');
  const { submitFlag } = await load('handlers/participant-handler/submit-flag.ts');
  const { buildStackPrefix } = await load('handlers/deploy-handler/naming.ts');
  const { createAggregateResolvers } = await load('control-data/aggregate-resolvers.ts');
  const { DEPLOYMENTS_SCHEMA_SQL } = await load('control-data/sql-deployments-repository.ts');
  const { EVENTS_SCHEMA_SQL } = await load('control-data/sql-events-repository.ts');
  const { FEATURE_FLAGS_SCHEMA_SQL } = await load('control-data/sql-feature-flags-repository.ts');
  const { parseScoringMetadata } = await import(join(platform, 'packages/problem-sdk/src/internal.ts'));

  const scoring = parseScoringMetadata(metadata.scoring);
  assert.equal(scoring?.kind, 'multi-flag', 'The platform does not read the scoring of this problem.');

  const db = new Database(':memory:');
  for (const schema of [EVENTS_SCHEMA_SQL, DEPLOYMENTS_SCHEMA_SQL, FEATURE_FLAGS_SCHEMA_SQL]) db.exec(schema);
  const run = (sql: string, params: any[] = []) => ({ changes: db.query(sql).run(...params).changes });
  const sql = {
    run,
    get: (text: string, params: any[] = []) => db.query(text).get(...params) ?? undefined,
    all: (text: string, params: any[] = []) => db.query(text).all(...params),
    batch: (statements: any[]) => db.transaction(() => statements.map(each => run(each.sql, each.params)))(),
  };
  // "turso" is the platform's name for its SQL backend.
  const runtime = createAggregateResolvers({ CONTROL_DATA_BACKEND: 'turso' }, async () => sql);
  const deployments = await runtime.resolveDeploymentsRepository({});
  const events = await runtime.resolveEventsRepository({});

  const tenantId = 'local-tenant', eventId = 'local-event', region = 'ap-northeast-1';
  const now = () => new Date().toISOString();
  const expiresAt = Math.floor(Date.now() / 1000) + 3600;
  await events.putEvent({
    eventId, tenantId, name: 'Local multi-flag rehearsal', status: 'READY', problems: [{ problemId }], teamCount: 2,
    createdAt: now(), updatedAt: now(), expiresAt, startsAt: new Date(Date.now() - 1000).toISOString(),
  });

  const sts = (account?: string) => ({
    send: async (command: any) => {
      const target = command.input.RoleArn?.split(':')[4] ?? account;
      return { Account: target, Credentials: { AccessKeyId: `TCSIM${target}`, SecretAccessKey: 'local-routing-only', SessionToken: 'local-routing-only' } };
    },
  });
  const clients = {
    sts: sts(),
    ssm: { send: async () => ({ Parameter: { Value: 'local-host-external-id-2026', Version: 1 } }) },
    cfnClient: ({ region, credentials }: any) => ({ send: (command: any) => send(credentials.AccessKeyId.slice(5), region, command) }),
    stsIdentityClient: ({ credentials }: any) => sts(credentials.AccessKeyId.slice(5)),
  };
  type Status = { StackStatus: string; StackStatusReason?: string };
  const target = (team: Team) => ({
    jobId: team.jobId, tenantId, region, awsAccountId: team.account,
    competitorRoleArn: `arn:aws:iam::${team.account}:role/LocalRoutingRole`, externalIdParameterName: '/local/external-id',
  });
  const shared = { runtime, tableName: '', eventsTableName: '', endpointsTableName: '', ddb: null, problemsScoring: {}, problemsEndpoints: {} };

  return {
    region,
    scoring,
    prefix: (team: Team) => buildStackPrefix(problemId, team.name) as string,
    async register(team: Team) {
      const at = now(), namePrefix = buildStackPrefix(problemId, team.name);
      await deployments.putDeployment({
        ...target(team), problemId, teamName: team.name, namePrefix, teamLoginKey: team.loginKey, teamId: team.jobId, eventId,
        status: 'PENDING', createdAt: at, updatedAt: at, expiresAt,
      });
      await deployments.markCreateInProgress(team.jobId, at);
    },
    async deploy(team: Team, templateBody: string, metadataText: string): Promise<string> {
      const namePrefix = buildStackPrefix(problemId, team.name);
      const { stackId } = await createStackForDeployment(
        { detail: { ...target(team), eventId, problemId, problemDir: `problems/challenges/${problemId}`, teamSlug: team.name, namePrefix } },
        { ...clients, tenkaCloudAccountId: '000000000000', resolveArtifacts: async () => ({ templateBody, cfnParameters: parseCfnParameters(metadataText) }) },
      );
      return stackId;
    },
    deployed: (team: Team, stackId: string, outputs: any[]) => deployments.markCreateSucceeded(team.jobId, stackId, JSON.stringify(outputs), undefined, now()),
    submit: (loginKey: string, flag: string, flagId?: string) => submitFlag(shared, { [problemId]: scoring }, loginKey, problemId, flag, flagId),
    async score(team: Team) {
      const [row] = await deployments.listByTeamLoginKey(team.loginKey);
      return { total: row?.score as number, events: (await deployments.listScoreEvents(team.jobId, { pageSize: 100 })).map((event: any) => [event.source, event.points]) };
    },
    async destroy(team: Team, stackId: string) {
      await deleteStackForDeployment({ detail: { ...target(team), stackName: stackId } }, clients);
    },
    /** What the platform's poll sees. A stack that is gone is DELETE_COMPLETE to it. */
    async deletion(team: Team, stackId: string): Promise<Status> {
      return (await describeDeleteStackForPoll({ detail: { ...target(team), stackName: stackId } }, clients)).Stacks[0];
    },
    destroyed: (team: Team) => deployments.markDeleted(team.jobId, now()),
    close: () => db.close(),
  };
}
