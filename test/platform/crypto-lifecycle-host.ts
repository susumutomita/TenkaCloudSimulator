/**
 * The parts of the pinned TenkaCloud platform that deploy a coordination Battle in
 * a team's own account, run its match, keep the official score and tear it down,
 * imported and called as they are. Replaced is only what they get injected in
 * production too: the AWS clients, the event bus, the bucket that holds the plugin
 * bundle, and the SQL driver under the repositories, here one SQLite file. STS is
 * the routing seam that README.md of this directory describes.
 *
 * The clock of a match is the `nowIso` argument that the handlers take. Nothing in
 * here writes the state of a match.
 */
import { join } from 'node:path';
import { Database } from 'bun:sqlite';

export interface Team {
  readonly name: string;
  readonly account: string;
  readonly teamId: string;
  readonly jobId: string;
  readonly loginKey: string;
}
export interface Match {
  readonly eventId: string;
  readonly startsAt: string;
  readonly endsAt: string;
}
type Send = (account: string, region: string, command: any) => Promise<any>;

const tenantId = 'local-tenant', region = 'ap-northeast-1', bucket = 'local-plugin-bundles';
const now = () => new Date().toISOString();
const expiresAt = Math.floor(Date.now() / 1000) + 8 * 3600;

export async function openHost(platform: string, problemRoot: string, problemId: string, file: string, send: Send) {
  const library = (path: string) => import(join(platform, 'infrastructure/lib', path));
  const load = (path: string) => library(`problem-deploy/${path}`);
  const { bundleCoordinationPlugins } = await library('utils/bundle-coordination-plugins.ts');
  const { discoverProblemsCoordination } = await library('utils/discover-problems-catalog.ts');
  const { createStackForDeployment, parseCfnParameters } = await load('handlers/cfn-deploy-handler/create-stack.ts');
  const { deleteStackForDeployment, describeDeleteStackForPoll } = await load('handlers/cfn-deploy-handler/delete-stack.ts');
  const { requestTeardown } = await load('handlers/deploy-handler/delete.ts');
  const { buildStackPrefix } = await load('handlers/deploy-handler/naming.ts');
  const { createS3PluginImporter, coordinationPluginS3Key, pluginBundleDigest } = await load('handlers/coordination-dispatcher-handler/s3-plugin-importer.ts');
  const { createCoordinationTickPass } = await load('handlers/generic-scoring-handler/coordination-tick.ts');
  const { coordinationScoreModes, handleCoordinationOp, handleCoordinationProjection, makeCoordinationScopeResolver } = await load('handlers/participant-handler/coordination-handler.ts');
  const { handleCoordinationTickBatch, parseCoordinationTickBatch } = await load('handlers/participant-handler/coordination-tick.ts');
  const { getLeaderboard } = await load('handlers/participant-handler/leaderboard.ts');
  const { lookupTeamByLoginKey } = await load('handlers/participant-handler/lookup.ts');
  const { listScoreEvents } = await load('handlers/participant-handler/score-events.ts');
  const { readSavedEvent } = await load('handlers/shared/saved-catalog-context.ts');
  const { createAggregateResolvers } = await load('control-data/aggregate-resolvers.ts');
  const { selectBackend } = await load('control-data/backend-config.ts');
  const { UnconfiguredCoordinationArtifactStore } = await load('control-data/coordination-artifact-store.ts');
  const { coordinationStateBudget } = await load('control-data/domain/coordination-budget.ts');
  const { DEFAULT_COORDINATION_RUN_ID } = await load('control-data/domain/coordination-scope.ts');
  const { COMPETITOR_ACCOUNTS_SCHEMA_SQL } = await load('control-data/sql-competitor-accounts-repository.ts');
  const { DEPLOYMENTS_SCHEMA_SQL } = await load('control-data/sql-deployments-repository.ts');
  const { EVENTS_SCHEMA_SQL } = await load('control-data/sql-events-repository.ts');
  const { FEATURE_FLAGS_SCHEMA_SQL } = await load('control-data/sql-feature-flags-repository.ts');

  const db = new Database(file);
  for (const schema of [EVENTS_SCHEMA_SQL, DEPLOYMENTS_SCHEMA_SQL, FEATURE_FLAGS_SCHEMA_SQL, COMPETITOR_ACCOUNTS_SCHEMA_SQL]) db.exec(schema);
  const run = (sql: string, params: any[] = []) => ({ changes: db.query(sql).run(...params).changes });
  const sql = {
    run,
    get: (text: string, params: any[] = []) => db.query(text).get(...params) ?? undefined,
    all: (text: string, params: any[] = []) => db.query(text).all(...params),
    batch: (statements: any[]) => db.transaction(() => statements.map(each => run(each.sql, each.params)))(),
  };
  // "turso" is the platform's name for its SQL backend.
  const env = { CONTROL_DATA_BACKEND: 'turso' };
  const runtime = { ...createAggregateResolvers(env, async () => sql), coordinationStateBudget: () => coordinationStateBudget(selectBackend(env), env) };
  const deployments = await runtime.resolveDeploymentsRepository({});
  const events = await runtime.resolveEventsRepository({});
  const accounts = await runtime.resolveCompetitorAccountsRepository({});

  // The platform bundles the plugin at synthesis and pins what it uploaded.
  const bundles: Record<string, string> = bundleCoordinationPlugins(problemRoot);
  const { [problemId]: declared } = discoverProblemsCoordination(problemRoot);
  const config = { [problemId]: declared };
  const importer = createS3PluginImporter({
    bucket,
    s3: {
      send: async (command: any) => {
        const id = Object.keys(bundles).find(each => coordinationPluginS3Key(each) === command.input.Key);
        return { Body: id && { transformToString: async () => bundles[id] } };
      },
    },
    resolveExpectedDigest: (id: string) => pluginBundleDigest(bundles[id]),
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
  const shared = {
    runtime, tableName: '', eventsTableName: '', endpointsTableName: '', competitorAccountsTableName: '', env: 'local', ddb: null,
    problemsScoring: {}, problemsEndpoints: {}, coordinationProblemIds: [problemId],
  };
  const store = { runtime, ddb: null, tableName: '', coordinationScoreModes: coordinationScoreModes(config) };
  const match = { importer, store, resolveScope: makeCoordinationScopeResolver(shared, config), artifacts: new UnconfiguredCoordinationArtifactStore() };
  const scope = (eventId: string) => ({ tenantId, eventId, problemId, runId: DEFAULT_COORDINATION_RUN_ID });

  return {
    /** Opens an event and the accounts of its teams, as an operator does before a deployment. */
    async open({ eventId, startsAt, endsAt }: Match, teams: readonly Team[]) {
      const at = now();
      await events.putEvent({ eventId, tenantId, name: 'Local coordination rehearsal', status: 'READY', problems: [{ problemId }], teamCount: teams.length, createdAt: at, updatedAt: at, expiresAt, startsAt, endsAt });
      for (const { account } of teams)
        await accounts.createAccount({ tenantId, awsAccountId: account, region, competitorRoleName: 'LocalRoutingRole', verified: true, createdAt: at, updatedAt: at, createdBy: 'local' });
    },
    async deploy({ eventId, startsAt, endsAt }: Match, team: Team, templateBody: string, metadataText: string): Promise<string> {
      const at = now(), namePrefix = buildStackPrefix(problemId, team.name);
      const target = { jobId: team.jobId, tenantId, region, awsAccountId: team.account, competitorRoleArn: `arn:aws:iam::${team.account}:role/LocalRoutingRole`, externalIdParameterName: '/local/external-id' };
      await deployments.putDeployment({
        ...target, problemId, teamName: team.name, namePrefix, teamLoginKey: team.loginKey, teamId: team.teamId, eventId,
        status: 'PENDING', createdAt: at, updatedAt: at, expiresAt, eventStartsAt: startsAt, eventEndsAt: endsAt,
      });
      await deployments.markCreateInProgress(team.jobId, at);
      const { stackId } = await createStackForDeployment(
        { detail: { ...target, eventId, problemId, problemDir: `problems/battles/${problemId}`, teamSlug: team.name, namePrefix } },
        { ...clients, tenkaCloudAccountId: '000000000000', resolveArtifacts: async () => ({ templateBody, cfnParameters: parseCfnParameters(metadataText) }) },
      );
      return stackId;
    },
    deployed: (team: Team, stackId: string, outputs: any[]) => deployments.markCreateSucceeded(team.jobId, stackId, JSON.stringify(outputs), undefined, now()),

    /** The scoring pass that the platform runs every minute, up to the dispatcher that it invokes. */
    async tick({ eventId }: Match, nowIso: string) {
      const invoke = async (_: string, batch: any) => {
        const event = await readSavedEvent(shared, tenantId, eventId);
        await handleCoordinationTickBatch({ importer, store, config, resolveCatalog: async () => ({ importer, store, config, event }) }, parseCoordinationTickBatch(JSON.parse(JSON.stringify(batch))));
      };
      const pass = createCoordinationTickPass(invoke, 'local-dispatcher', new Set([problemId]), deployments);
      await pass.collect((await deployments.listByTenantAndEvent(tenantId, eventId)).filter((row: any) => row.status === 'COMPLETE'), nowIso);
      await pass.run(Date.parse(nowIso), nowIso);
    },
    submit: (team: Team, op: unknown, nowIso: string) => handleCoordinationOp(match, team.loginKey, op, nowIso, problemId),
    view: (team: Team, nowIso: string) => handleCoordinationProjection(match, team.loginKey, problemId, nowIso),

    /** What the participant's portal shows, and the official score under it. */
    portal: (team: Team) => lookupTeamByLoginKey(shared, team.loginKey),
    leaderboard: (team: Team) => getLeaderboard(shared, team.loginKey),
    ledger: (team: Team) => listScoreEvents(shared, team.loginKey),
    score: async (team: Team) => (await deployments.getDeployment(team.jobId)).score as number,
    /** The version of the stored match, and nothing of what is in it. */
    version: async ({ eventId }: Match) => (await deployments.readCoordinationState(scope(eventId)))?.version as number | undefined,

    /** The operator's teardown request, and what the platform's deletion worker does with it. */
    async destroy(team: Team) {
      const requests: any[] = [];
      const bus = { send: async (command: any) => { requests.push(...command.input.Entries); return { FailedEntryCount: 0 }; } };
      const outcome = await requestTeardown({ ...shared, events: bus, eventBusName: 'local' }, tenantId, team.jobId, Date.now());
      if (outcome.kind !== 'accepted' || requests.length !== 1) throw new Error(`The teardown was not accepted: ${outcome.kind}`);
      const detail = JSON.parse(requests[0].Detail);
      await deleteStackForDeployment({ detail }, clients);
      // A stack that is gone is DELETE_COMPLETE to the platform's poll.
      return async (): Promise<{ StackStatus: string; StackStatusReason?: string }> => (await describeDeleteStackForPoll({ detail }, clients)).Stacks[0];
    },
    destroyed: (team: Team) => deployments.markDeleted(team.jobId, now()),
    close: () => db.close(),
  };
}
