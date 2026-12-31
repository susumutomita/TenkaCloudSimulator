import {AMPLIFY_APPS_PRODUCT,amplifyAppsAlias,amplifyAppsAvailable,amplifyAppsHref,amplifyAppsRoute} from './amplify-apps.mjs';
import {KINESIS_DATA_STREAMS_PRODUCT,kinesisDataStreamsAlias,kinesisDataStreamsAvailable,kinesisDataStreamsHref,kinesisDataStreamsRoute} from './kinesis-data-streams.mjs';
import {imageBuilderDefinitionsAvailable,imageBuilderDefinitionsHref,imageBuilderDefinitionsRoute} from './image-builder-definitions.mjs';
import {cloudTrailHistoryOnly,cloudTrailTrailsAvailable,cloudTrailTrailsHref,cloudTrailTrailsRoute} from './cloudtrail-trails.mjs';
import {cloudWatchAIOpsAvailable,cloudWatchAIOpsLegacyCatalogRoute,cloudWatchAIOpsRoute} from './cloudwatch-ai-ops.mjs';
import {appConfigApplicationsRoute} from './appconfig-applications.mjs';
import {TIMESTREAM_CATALOG_PRODUCT, TIMESTREAM_PRODUCT_ID, timestreamCatalogLandingHref, timestreamCatalogProduct} from './timestream-catalog-route.mjs';
import {notificationRulesAvailable} from './codestar-notifications.mjs';
import {cloudFrontAvailable} from './cloudfront-local.mjs';
import {elbAvailable} from './elb.mjs';
import {scalingPlansAvailable} from './autoscaling-plans.mjs';
import {sakuraNetworkEndpoint} from './sakura-network.mjs';
import {sakuraObjectStorageEndpoint} from './sakura-object-storage.mjs';
import {sakuraAppRunEndpoint} from './sakura-apprun.mjs';
import {sakuraServerEndpoint} from './sakura-server-read.mjs';
import {cognitoPasswordAvailable} from './cognito-password.mjs';
import {healthAppointmentsAdvertised} from './connect-health-appointments.mjs';
import {connectDecisionsAdvertised} from './connect-decisions.mjs';
import {rePostMemberAdvertised} from './repostspace-member.mjs';
import {codeCatalystAdvertised} from './codecatalyst.mjs';
import {claudeAdvertised} from './claude-client.mjs';
import {supportAdvertised} from './support-client.mjs';
import {route53ConsoleAdvertised} from './route53-console.mjs';
import {batchScope} from './gcp-batch.mjs';
import {cloudSQLScope} from './gcp-cloudsql.mjs';
import {bigQueryScope} from './gcp-bigquery.mjs';
import {bigtableScope} from './gcp-bigtable.mjs';
import {mediaCDNScope} from './gcp-media-cdn.mjs';
import {dataflowScope} from './gcp-dataflow.mjs';
import {isMessaging, messagingScope} from './gcp-messaging.mjs';
import {earthEngineScope} from './gcp-earth-engine.mjs';
import {telcoScope} from './gcp-telco-automation.mjs';
import {licenseScope} from './gcp-license-manager.mjs';
import {errorReportingScope} from './gcp-error-reporting.mjs';
import {profilerScope} from './gcp-profiler.mjs';
import {firebaseStorageScope} from './gcp-firebase-storage.mjs';
import {traceConfiguration} from './gcp-trace.mjs';
import {rosaScope} from './rosa.mjs';
import {vmwareCloudScope} from './vmware-cloud.mjs';

// Console discovery only: this catalog never grants API or exercise authority.
export const PROVIDERS = Object.freeze([
  {id: 'aws', label: 'AWS', defaultService: 'home'},
  {id: 'gcp', label: 'Google Cloud', defaultService: 'gcp-storage'},
  {id: 'azure', label: 'Azure', defaultService: 'azure-blob'},
  {id: 'sakura', label: 'Sakura Cloud', defaultService: 'sakura-disks'},
  {id: 'vmware', label: 'VMware Cloud', defaultService: 'vmware-cloud'},
  {id: 'rosa', label: 'ROSA', defaultService: 'rosa-clusters'},
]);
export const SERVICES = Object.freeze([
  {id: 'ec2', provider: 'aws', label: 'EC2', capability: 'ec2', route: '/ec2', keywords: 'instance compute インスタンス コンピューティング'},
  {id: 'vpc', provider: 'aws', label: 'VPC', capability: 'ec2', route: '/vpc', keywords: 'network virtual private cloud ネットワーク 仮想プライベートクラウド'},
  {id: 's3', provider: 'aws', label: 'S3', capability: 's3', route: '/s3', keywords: 'bucket object バケット オブジェクト ストレージ'},
  {id: 'ssm', provider: 'aws', label: 'Systems Manager', capability: 'ssm', route: '/parameters', category: 'management', keywords: 'parameter store パラメータ 設定 システムマネージャー パラメータストア'},
  {id: 'ssm-inventory', provider: 'aws', label: 'Systems Manager Inventory', capability: 'ssm', route: '/ssm-inventory', product: 'ssm', keywords: 'custom inventory managed node カスタムインベントリ'},
  {id: 'ssm-documents', provider: 'aws', label: 'SSM Documents', capability: 'ssm', route: '/ssm-documents', product: 'ssm', keywords: 'systems manager documents versions compare ドキュメント バージョン'},
  {id: 'ssm-session', provider: 'aws', label: 'Session Manager', capability: 'ssm', route: '/session-manager', product: 'ssm', keywords: 'systems manager session shell terminal connect セッションマネージャー セッション ターミナル 接続 システムマネージャー'},
  {id: 'cloudshell', provider: 'aws', label: 'CloudShell', capability: 'cloudshell', route: '/cloudshell', keywords: 'shell terminal aws cli command line シェル ターミナル コマンド クラウドシェル'},
  {id: 'lambda', provider: 'aws', label: 'Lambda', capability: 'lambda', route: '/lambda', keywords: 'function 関数 ラムダ'},
  {id: 'iam', provider: 'aws', label: 'IAM', capability: 'iam', route: '/iam', keywords: 'role identity ロール 権限 アイアム アクセス管理'},
  {id: 'wafv2', provider: 'aws', label: 'AWS WAF', capability: 'wafv2', route: '/wafv2', keywords: 'web acl firewall rules ウェブACL ファイアウォール ルール'},
  {id: 'apigateway', provider: 'aws', label: 'API Gateway', capability: 'apigateway', route: '/apigateway', keywords: 'rest api エーピーアイ APIゲートウェイ ゲートウェイ'},
  {id: 'cfn', provider: 'aws', label: 'CloudFormation', capability: 'cloudformation', route: '/stacks', keywords: 'stack template スタック テンプレート クラウドフォーメーション'},
  {id: 'kms', provider: 'aws', label: 'Key Management Service', capability: 'kms', route: '/kms', keywords: 'kms encryption key 暗号 キー 暗号化 キー管理'},
  {id: 'dynamodb', provider: 'aws', label: 'DynamoDB', capability: 'dynamodb', route: '/dynamodb', keywords: 'table item key-value database ddb ダイナモ ダイナモDB テーブル 項目 キー データベース'},
  {id: 'codestar-notifications', provider: 'aws', label: 'AWS CodeStar Notifications', capability: 'codestar-notifications', route: '/codestar-notifications', keywords: 'notification rules codecommit branches SNS SQS 通知ルール ブランチ'},
  {id: 'cloudfront', provider: 'aws', label: 'CloudFront', capability: 'cloudfront', route: '/cloudfront', keywords: 'cloudfront distribution cache invalidation s3 ディストリビューション キャッシュ 無効化'},
  {id: 'elasticloadbalancing', provider: 'aws', label: 'Elastic Load Balancing', capability: 'elasticloadbalancing', route: '/elasticloadbalancing', keywords: 'ALB load balancer listeners target health ロードバランサー リスナー ターゲット'},
  {id: 'autoscaling-plans', provider: 'aws', label: 'AWS Auto Scaling Plans', capability: 'autoscaling-plans', route: '/autoscaling-plans', keywords: 'scaling plans capacity dynamodb スケーリングプラン テーブル 容量'},
  {id: 'route53', provider: 'aws', label: 'Route 53', capability: 'route53', route: '/route53', keywords: 'dns hosted zones records ptr reverse lookup 公開ホストゾーン 逆引き レコード'},
  {id: 'cognito-idp', provider: 'aws', label: 'Amazon Cognito', capability: 'cognito-idp', route: '/cognito-idp', keywords: 'user pool application password sign in register ユーザープール 利用者 登録 サインイン'},
  {id: 'connect-health-appointments', provider: 'aws', label: 'Amazon Connect Health', capability: 'connect-health-appointments', route: '/connect-health-appointments', keywords: 'appointment practice booking 予約の練習'},
  {id: 'connect-decisions', provider: 'aws', label: 'Amazon Connect Decisions', capability: 'connect-decisions', route: '/connect-decisions', keywords: 'inventory stock insights shortages supply chain 在庫 不足 推奨'},
  {id: 'repostspace-member', provider: 'aws', label: 'AWS re:Post Private', capability: 'repostspace-member', route: '/repostspace-member', keywords: 'repost channels questions member スペース チャンネル 質問'},
  {id: 'codecatalyst', provider: 'aws', label: 'Amazon CodeCatalyst', capability: 'codecatalyst', route: '/codecatalyst', keywords: 'spaces projects workflows スペース プロジェクト ワークフロー'},
  {id: 'claude-platform', provider: 'aws', label: 'Claude Platform on AWS', capability: 'aws-external-anthropic', route: '/claude-platform', keywords: 'anthropic workspaces local inference クロード ワークスペース ローカル推論'},
  {id: 'support', provider: 'aws', label: 'AWS Support', capability: 'support', route: '/support', keywords: 'support cases communication attachments サポート ケース メッセージ 添付ファイル'},
  {id: 'simpledb', provider: 'aws', label: 'SimpleDB', capability: 'simpledb', route: '/simpledb', keywords: 'database domain item attributes conditional データベース ドメイン 項目 属性'},
  {id: 'sns', provider: 'aws', label: 'SNS', capability: 'sns', route: '/sns', keywords: 'simple notification service subscription topic サブスクリプション トピック 通知'},
  {id: 'sqs', provider: 'aws', label: 'SQS', capability: 'sqs', route: '/sqs', keywords: 'queue message messaging キュー メッセージ メッセージング シンプルキューサービス'},
  {id: 'cloudwatch', provider: 'aws', label: 'CloudWatch', capability: 'cloudwatch', route: '/cloudwatch', category: 'management', keywords: 'metric alarm statistics monitoring cloudwatch logs log group stream メトリクス アラーム ログ グループ ストリーム 監視'},
  {id: 'logs', provider: 'aws', label: 'CloudWatch Logs', capability: 'logs', route: '/cloudwatch/logs', product: 'cloudwatch', keywords: 'log group stream monitoring ログ グループ ストリーム 監視'},
  {id: 'aiops', provider: 'aws', label: 'AI Operations configuration', route: '/cloudwatch-ai-operations', product: 'cloudwatch'},
  {id: 'secretsmanager', provider: 'aws', label: 'Secrets Manager', capability: 'secretsmanager', route: '/secretsmanager', keywords: 'secret version credential credentials シークレット バージョン 秘密 認証情報'},
  {id: 'catalog', provider: 'aws', label: 'Service catalog', capability: 'catalog', route: '/catalog', keywords: 'catalog metadata control plane カタログ サービス メタデータ'},
  {id: 'gcp-storage', provider: 'gcp', label: 'Cloud Storage', route: '/gcp-storage', keywords: 'google bucket object バケット オブジェクト ストレージ クラウドストレージ'},
  {id: 'gcp-catalog', provider: 'gcp', label: 'Service catalog', route: '/gcp-catalog', keywords: 'google catalog api metadata カタログ サービス'},
  {id: 'gcp-batch', provider: 'gcp', label: 'Batch', route: '/gcp-batch', keywords: 'google cloud batch job task script python ジョブ タスク バッチ スクリプト'},
  {id: 'gcp-cloudsql', provider: 'gcp', label: 'Cloud SQL', route: '/gcp-cloudsql', keywords: 'google cloud sql database instance mysql postgresql user データベース インスタンス ユーザー'},
  {id: 'gcp-bigquery', provider: 'gcp', label: 'BigQuery', route: '/gcp-bigquery', keywords: 'google cloud bigquery sql query dataset table analytics data warehouse クエリ データセット テーブル 分析 データウェアハウス'},
  {id: 'gcp-bigtable', provider: 'gcp', label: 'Bigtable', route: '/gcp-bigtable', keywords: 'google cloud bigtable instance cluster table row nosql wide column インスタンス クラスタ テーブル 行 列ファミリー'},
  {id: 'gcp-dataflow', provider: 'gcp', label: 'Dataflow', route: '/gcp-dataflow', keywords: 'google cloud dataflow job pipeline template word count apache beam batch ジョブ パイプライン テンプレート データ処理'},
  {id: 'gcp-pubsub', provider: 'gcp', label: 'Pub/Sub', route: '/gcp-pubsub', keywords: 'google cloud pubsub pub sub topic subscription message publish pull トピック サブスクリプション メッセージ パブリッシュ'},
  {id: 'gcp-cloud-tasks', provider: 'gcp', label: 'Cloud Tasks', route: '/gcp-cloud-tasks', keywords: 'google cloud tasks queue task retry app engine キュー タスク 再試行'},
  {id: 'gcp-cloud-scheduler', provider: 'gcp', label: 'Cloud Scheduler', route: '/gcp-cloud-scheduler', keywords: 'google cloud scheduler cron job schedule ジョブ スケジュール 定期実行'},
  {id: 'gcp-earth-engine', provider: 'gcp', label: 'Earth Engine', route: '/gcp-earth-engine', keywords: 'google cloud earth engine image geotiff raster pixel ndvi satellite remote sensing 衛星画像 ラスター ピクセル リモートセンシング'},
  {id: 'gcp-dns', provider: 'gcp', label: 'Cloud DNS', route: '/gcp-dns', keywords: 'google cloud dns managed zones records ゾーン レコード'},
  {id: 'gcp-firebase-storage', provider: 'gcp', label: 'Cloud Storage for Firebase', route: '/gcp-firebase-storage', keywords: 'google firebase bucket link リンク バケット ストレージ'},
  {id: 'gcp-media-cdn', provider: 'gcp', label: 'Media CDN', route: '/gcp-media-cdn', keywords: 'google cloud media cdn edge cache service origin keyset signed url 配信 キャッシュ オリジン キーセット 署名付き'},
  {id: 'gcp-telco-automation', provider: 'gcp', label: 'Telecom Network Automation', route: '/gcp-telco-automation', keywords: 'telcoautomation blueprints テレコム ブループリント'},
  {id: 'gcp-license-manager', provider: 'gcp', label: 'License Manager', route: '/gcp-license-manager', keywords: 'google cloud regional license configuration ライセンス マネージャー'},
  {id: 'gcp-error-reporting', provider: 'gcp', label: 'Error Reporting', route: '/gcp-error-reporting', keywords: 'google cloud operations errors groups reporting エラー グループ'},
  {id: 'gcp-profiler', provider: 'gcp', label: 'Profiler', route: '/gcp-profiler', keywords: 'google cloud profiler profiles pprof cpu heap wall observability プロファイラ プロファイル 観測'},
  {id: 'gcp-trace', provider: 'gcp', label: 'Trace', route: '/gcp-trace', keywords: 'google cloud trace explorer span observations observability トレース スパン 観測'},
  {id: 'gcp-appengine', provider: 'gcp', label: 'App Engine', route: '/gcp-appengine', keywords: 'google app engine appengine gae application version traffic split firewall python wsgi アプリ アプリケーション バージョン トラフィック ファイアウォール'},
  {id: 'azure-queue', provider: 'azure', label: 'Queue Storage', route: '/azure-queue', keywords: 'azure storage queue message キュー ストレージ メッセージ'},
  {id: 'azure-blob', provider: 'azure', label: 'Blob Storage', route: '/azure-blob', keywords: 'container blob コンテナー コンテナ ブロブ ストレージ ブロブストレージ'},
  {id: 'azure-arm', provider: 'azure', label: 'Resource Manager', route: '/azure-arm', keywords: 'arm resource group subscription リソース グループ リソースグループ サブスクリプション リソースマネージャー'},
  {id: 'sakura-network', provider: 'sakura', label: 'Network', route: '/sakura-network', keywords: 'sakura cloud switch interface NIC bridge packet filter さくらのクラウド ネットワーク スイッチ ブリッジ パケットフィルター インターフェース'},
  {id: 'sakura-object-storage', provider: 'sakura', label: 'Object Storage', route: '/sakura-object-storage', keywords: 'sakura cloud accounts buckets permissions usage さくらのクラウド オブジェクトストレージ バケット パーミッション 使用量'},
  {id: 'sakura-apprun', provider: 'sakura', label: 'AppRun', route: '/sakura-apprun', keywords: 'sakura cloud applications shared さくらのクラウド 共用型 アプリケーション'},
  {id: 'sakura-servers', provider: 'sakura', label: 'Servers', route: '/sakura-servers', keywords: 'sakura cloud server metadata さくらのクラウド サーバ メタデータ'},
  {id: 'sakura-disks', provider: 'sakura', label: 'Disks', route: '/sakura-disks', keywords: 'sakura cloud disk configuration storage さくらのクラウド さくら ディスク 構成 ストレージ'},
  {id: 'rosa-clusters', provider: 'rosa', label: 'ROSA clusters', route: '/rosa-clusters', keywords: 'Red Hat OpenShift Service on AWS ワーカー クラスター'},
  {id: 'vmware-cloud', provider: 'vmware', label: 'VMware Cloud on AWS', route: '/vmware-cloud', keywords: 'vmware vmc sddc cluster esxi vcenter クラスター ホスト'},
]);
const timestreamProduct = Object.freeze({id: TIMESTREAM_PRODUCT_ID, provider: 'aws',
  label: TIMESTREAM_CATALOG_PRODUCT.title, category: TIMESTREAM_CATALOG_PRODUCT.category});
const imageBuilderProduct = Object.freeze({id:'imagebuilder',provider:'aws',label:'EC2 Image Builder',category:'compute'});
const cloudTrailProduct = Object.freeze({id:'cloudtrail',provider:'aws',label:'CloudTrail',category:'management'});
const kinesisProduct = Object.freeze({...KINESIS_DATA_STREAMS_PRODUCT,provider:'aws'});
const amplifyProduct = Object.freeze({...AMPLIFY_APPS_PRODUCT,provider:'aws'});
export function serviceDescriptor(id) {
  return id === amplifyProduct.id ? amplifyProduct : id === kinesisProduct.id ? kinesisProduct : id === 'imagebuilder' ? imageBuilderProduct : id === 'cloudtrail' ? cloudTrailProduct : id === 'ssm-appconfig' ? {id,provider:'aws',product:'ssm'} :
    id === TIMESTREAM_PRODUCT_ID ? timestreamProduct : SERVICES.find(service => service.id === id);
}
export function serviceProduct(id) { return serviceDescriptor(id)?.product ?? id; }
export function providerForService(id) { return id === 'home' ? 'aws' : serviceDescriptor(id)?.provider ?? null; }
// Discovery only; server-side trusted Actor/owner checks remain authoritative.
// No environment/project/owner is inferred from client headers or AWS regions.
export function sakuraConfiguration(capabilities) {
  const scope = capabilities?.sakura;
  if (!Array.isArray(capabilities?.providers) || !capabilities.providers.includes('sakura')
      || scope?.console !== true || scope.apiVersion !== '1.1'
      || scope.service !== 'IaaS Disk configuration' || scope.availabilityReported !== false
      || typeof scope.endpoint !== 'string') return null;
  const match = /^\/_simulator\/providers\/sakura\/cloud\/zone\/([a-z0-9][a-z0-9-]{0,31})\/api\/cloud\/1\.1\/disk$/.exec(scope.endpoint);
  const expected = ['GET /disk','POST /disk','GET /disk/{id}','PUT /disk/{id}','DELETE /disk/{id}'];
  if (!match || !Array.isArray(scope.operations) || scope.operations.length !== expected.length
      || new Set(scope.operations).size !== expected.length
      || !expected.every(operation => scope.operations.includes(operation))) return null;
  return {endpoint: scope.endpoint, zone: match[1]};
}
const dnsOperations = ['managedZones.list', 'managedZones.create', 'managedZones.get', 'resourceRecordSets.list'];
function dnsConfigured(cap) {
  return cap?.console === true && cap.api === 'dns.v1'
    && typeof cap.project === 'string' && /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(cap.project)
    && cap.endpoint === '/_simulator/providers/gcp/dns/v1/projects/' + cap.project + '/managedZones'
    && Array.isArray(cap.operations) && new Set(cap.operations).size === cap.operations.length
    && dnsOperations.every(op => cap.operations.includes(op))
    && cap.operations.every(op => dnsOperations.includes(op) || op === 'changes.create' || op === 'changes.list');
}
export function dnsCapabilitiesForPrincipal(session, epoch, principal, discovered) {
  if (!session || epoch === 0) return session;
  return {...session, gcpDns: discovered?.epoch === epoch && discovered.principal === principal ? discovered.value : undefined};
}
const queueOperations = ['CreateQueue', 'DeleteQueue', 'PutMessage', 'GetMessages', 'PeekMessages', 'UpdateMessage', 'DeleteMessage', 'ClearMessages'];
function queueConfigured(scope) {
  return scope?.console === true && scope.apiVersion === '2023-11-03'
    && typeof scope.account === 'string' && /^[a-z0-9]{3,24}$/.test(scope.account)
    && scope.endpoint === '/_simulator/providers/azure-queue/' + scope.account
    && Array.isArray(scope.operations) && queueOperations.every(op => scope.operations.includes(op));
}
export function queueCapabilitiesForPrincipal(session, epoch, principal, discovered) {
  if (!session || epoch === 0) return session;
  const queue = discovered?.epoch === epoch && discovered.principal === principal ? discovered.queue : undefined;
  return {...session, azureQueue: queue};
}
export function traceCapabilitiesForPrincipal(session, epoch, principal, discovered) {
  if (!session || epoch === 0) return session;
  const current = discovered?.epoch === epoch && discovered.principal === principal ? discovered : undefined;
  return {...session, gcpTrace: current?.trace, gcpErrorReporting: current?.errorReporting, gcpProfiler: current?.profiler, gcpFirebaseStorage: current?.firebaseStorage, gcpBatch: current?.batch, gcpCloudSQL: current?.cloudSQL, gcpBigQuery: current?.bigQuery, gcpBigtable: current?.bigtable, gcpMediaCDN: current?.mediaCDN, gcpDataflow: current?.dataflow, gcpEarthEngine: current?.earthEngine, gcpPubSub: current?.pubSub, gcpCloudTasks: current?.cloudTasks, gcpCloudScheduler: current?.cloudScheduler, vmwareCloud: current?.vmwareCloud, rosa: current?.rosa, sakuraNetwork: current?.sakuraNetwork, sakuraObjectStorage: current?.sakuraObjectStorage, sakuraServer: current?.sakuraServer};
}
export function sakuraServerConfiguration(capabilities) {
  const scope = capabilities?.sakuraServer;
  if (!Array.isArray(capabilities?.providers) || !capabilities.providers.includes('sakura')
      || capabilities.consoleScope || scope?.console !== true || scope.availabilityReported !== false
      || !sakuraServerEndpoint(scope)) return null;
  return scope;
}
export function serviceAvailable(id, capabilities) {
  if (id === 'home') return !!capabilities;
  // These named views need a bound browser origin, operator authentication and the selected actor.
  if (id === 'ssm-appconfig' || id === 'cloudtrail' || id === 'imagebuilder' || id === 'aiops' || id === kinesisProduct.id || id === amplifyProduct.id) return false;
  const service = serviceDescriptor(id);
  if (!service || !capabilities) return false;
  // A participant handoff exposes only its bound parameter, terminal or
  // managed inventory target. This presentation restriction never
  // replaces the server's exact-resource authorization.
  const handoff = capabilities.consoleScope;
  // Every sign-in of a participant has CloudShell beside its target. An operator has no role for it.
  if (id === 'cloudshell') return !!handoff && capabilities.services?.cloudshell?.console === true;
  if (handoff?.cloudShell === true) return false;
  if (handoff?.inventoryInstanceId !== undefined) {
    const inventory = capabilities.services?.ssm?.customInventory;
    return id === 'ssm-inventory' && handoff.instanceId === undefined && handoff.parameterName === undefined
      && /^i-[a-f0-9]{17}$/.test(handoff.inventoryInstanceId) && inventory?.enabled === true
      && Array.isArray(inventory.operations) && ['PutInventory', 'ListInventoryEntries'].every(op => inventory.operations.includes(op));
  }
  if (id === 'ssm-inventory') return false;
  if (id === 'ssm-session') return typeof handoff?.instanceId === 'string' && !!capabilities.services?.ssm;
  if (handoff && (typeof handoff.instanceId === 'string' ? id !== 'ec2' : id !== 'ssm')) return false;
  if (id === 'ec2' || id === 'vpc') {
    const ec2=capabilities.services?.ec2;
    return ec2?.console === true && Array.isArray(ec2.operations) && ['DescribeInstances','DescribeVpcs'].every(op=>ec2.operations.includes(op));
  }
  if (id === 'codestar-notifications') return notificationRulesAvailable(capabilities);
  if (id === 'cloudfront') return cloudFrontAvailable(capabilities);
  if (id === 'elasticloadbalancing') return elbAvailable(capabilities);
  if (id === 'autoscaling-plans') return scalingPlansAvailable(capabilities);
  if (id === 'route53') return route53ConsoleAdvertised(capabilities);
  if (id === 'cognito-idp') return cognitoPasswordAvailable(capabilities) || capabilities.emulatorResources?.[id] === 'all';
  if (id === 'connect-health-appointments') return healthAppointmentsAdvertised(capabilities);
  if (id === 'connect-decisions') return connectDecisionsAdvertised(capabilities);
  if (id === 'repostspace-member') return rePostMemberAdvertised(capabilities);
  if (id === 'codecatalyst') return codeCatalystAdvertised(capabilities);
  if (id === 'claude-platform') return claudeAdvertised(capabilities);
  if (id === 'support') return supportAdvertised(capabilities);
  if (id === 'cloudwatch') {
    const scope = capabilities.services?.cloudwatch;
    return scope?.console === true && scope.alarms === true && Array.isArray(scope.operations)
      && ['DescribeAlarms', 'GetMetricStatistics'].every(action => scope.operations.includes(action));
  }
  if (id === 'simpledb') {
    const scope = capabilities.services?.simpledb;
    return scope?.console === true && scope.region === 'us-east-1' && scope.conditionalPut === true
      && Array.isArray(scope.operations)
      && ['ListDomains', 'CreateDomain', 'GetAttributes', 'PutAttributes'].every(op => scope.operations.includes(op));
  }
  if (id === 'sns') {
    const scope = capabilities.services?.sns;
    return scope?.console === true && Array.isArray(scope.operations)
      && ['ListTopics', 'ListSubscriptionsByTopic', 'Subscribe', 'Unsubscribe'].every(op => scope.operations.includes(op));
  }
  if (id === 'ssm-documents') {
    const documents = capabilities.services?.ssm?.documentManagement;
    return documents?.definitionOnly === true && documents.execution === false
      && Array.isArray(documents.operations)
      && ['ListDocuments', 'ListDocumentVersions', 'GetDocument'].every(op => documents.operations.includes(op));
  }
  if (service.provider === 'aws') return !!capabilities.services?.[service.capability];
  if (id === 'sakura-network') return sakuraNetworkEndpoint(capabilities) !== null;
  if (id === 'sakura-object-storage') return sakuraObjectStorageEndpoint(capabilities) !== null;
  if (id === 'sakura-apprun') return sakuraAppRunEndpoint(capabilities) !== null;
  if (id === 'sakura-servers') return sakuraServerConfiguration(capabilities) !== null;
  if (service.provider === 'sakura') return sakuraConfiguration(capabilities) !== null;
  if (service.provider === 'rosa') return rosaScope(capabilities) !== null;
  if (service.provider === 'vmware') return vmwareCloudScope(capabilities) !== null;
  if (service.id === 'gcp-appengine') return typeof capabilities.gcpAppEngine?.endpoint === 'string' && typeof capabilities.gcpAppEngine.project === 'string'
    && capabilities.gcpAppEngine.project.length > 0 && typeof capabilities.gcpAppEngine.dataPlane === 'string';
  if (service.id === 'gcp-dns') return dnsConfigured(capabilities.gcpDns);
  if (service.id === 'gcp-batch') return batchScope(capabilities.gcpBatch) !== null;
  if (service.id === 'gcp-cloudsql') return cloudSQLScope(capabilities.gcpCloudSQL) !== null;
  if (service.id === 'gcp-bigquery') return bigQueryScope(capabilities.gcpBigQuery) !== null;
  if (service.id === 'gcp-bigtable') return bigtableScope(capabilities.gcpBigtable) !== null;
  if (service.id === 'gcp-media-cdn') return mediaCDNScope(capabilities.gcpMediaCDN) !== null;
  if (service.id === 'gcp-dataflow') return dataflowScope(capabilities.gcpDataflow) !== null;
  if (isMessaging(service.id)) return messagingScope(service.id, capabilities) !== null;
  if (service.id === 'gcp-earth-engine') return earthEngineScope(capabilities.gcpEarthEngine) !== null;
  if (service.id === 'gcp-telco-automation') return telcoScope(capabilities.gcpTelcoAutomation) !== null;
  if (service.id === 'gcp-license-manager') return licenseScope(capabilities.gcpLicenseManager) !== null;
  if (service.id === 'gcp-firebase-storage') return firebaseStorageScope(capabilities.gcpFirebaseStorage) !== null;
  if (service.id === 'gcp-error-reporting') return errorReportingScope(capabilities.gcpErrorReporting) !== null;
  if (service.id === 'gcp-profiler') return profilerScope(capabilities.gcpProfiler) !== null;
  if (service.id === 'gcp-trace') return traceConfiguration(capabilities.gcpTrace) !== null;
  if (service.id === 'gcp-catalog') return Array.isArray(capabilities.gcpCatalog?.apis) && capabilities.gcpCatalog.apis.length > 0;
  if (service.id === 'azure-queue') return queueConfigured(capabilities.azureQueue);
  if (service.id === 'azure-arm') return Array.isArray(capabilities.azureCatalog?.providers) && capabilities.azureCatalog.providers.length > 0
    && typeof capabilities.azureCatalog.descriptors === 'string';
  const scope = capabilities.cloudStorage?.[service.provider];
  return service.provider === 'gcp' ? typeof scope?.project === 'string' && scope.project.length > 0
    : typeof scope?.account === 'string' && scope.account.length > 0;
}
// Prefer the existing metrics and alarms screen; a logs-only capability
// configuration still has a working product entry. Direct routes keep their
// individual capability checks.
export function cloudWatchLandingService(capabilities, region = 'us-east-1', browser = {}) {
  if (serviceAvailable('cloudwatch', capabilities)) return 'cloudwatch';
  if (serviceAvailable('logs', capabilities)) return 'logs';
  if (cloudWatchAIOpsAvailable(capabilities, region, browser)) return 'aiops';
  return null;
}
export function cloudWatchHref(id, region) {
  return '#' + hashForService(id) + '?' + new URLSearchParams({region}).toString();
}
export function cloudWatchLandingHref(capabilities, region, browser) {
  const id = cloudWatchLandingService(capabilities, region, browser);
  return id ? cloudWatchHref(id, region) : null;
}
function cloudWatchPaneAvailable(id, capabilities, region, browser) {
  return id === 'aiops' ? cloudWatchAIOpsAvailable(capabilities, region, browser) : serviceAvailable(id, capabilities);
}
export function cloudWatchSections(capabilities, region, browser) {
  return ['cloudwatch', 'logs', 'aiops'].filter(id => cloudWatchPaneAvailable(id, capabilities, region, browser))
    .map(id => ({id, href: cloudWatchHref(id, region)}));
}
const cloudWatchAliases = ['cloudwatch','amazon cloudwatch','aws cloudwatch'];
const cloudWatchSearchPanes = [
  ['logs', ['cloudwatch logs','amazon cloudwatch logs','aws cloudwatch logs','log management','log group','log groups','ロググループ','ログ管理','cloudwatch ログ']],
  ['cloudwatch', ['cloudwatch metrics','cloudwatch alarms','cloudwatch メトリクス','cloudwatch アラーム']],
  ['aiops', ['aiops','ai ops','ai operations','ai operations configuration','cloudwatch aiops','cloudwatch ai operations',
    'cloudwatch investigations','investigation group','investigation groups','調査グループ','ai オペレーション']],
];
// Resolving a URL on startup, Back/Forward and reload must choose the same
// regional inventory. Previously saved regionless links use the default.
export function cloudWatchRouteRegion(hash) {
  const aiOps = cloudWatchAIOpsRoute(hash);
  if (aiOps !== undefined) return aiOps?.region ?? null;
  if (serviceProduct(serviceFromHash(hash)) !== 'cloudwatch') return null;
  const region = new URLSearchParams(hash.split('?')[1] ?? '').get('region');
  return region || 'us-east-1';
}
// AWS presents these as tools of one Systems Manager product, not separate
// owner products. Keep the original direct paths and their own capabilities.
// https://docs.aws.amazon.com/systems-manager/latest/userguide/
const systemsManagerPages = [
  ['ssm', 'Parameter Store', 'パラメータストア', ['parameter store', 'systems manager parameter store', 'aws systems manager parameter store', 'パラメータストア']],
  ['ssm-documents', 'Documents', 'ドキュメント', ['documents', 'ssm documents', 'systems manager documents', 'aws systems manager documents', 'ドキュメント']],
  ['ssm-inventory', 'Inventory', 'インベントリ', ['inventory', 'ssm inventory', 'systems manager inventory', 'aws systems manager inventory', 'インベントリ']],
  ['ssm-session', 'Session Manager', 'セッションマネージャー', ['session manager', 'ssm session manager', 'systems manager session manager', 'セッションマネージャー']],
];
const systemsManagerAliases = ['systems manager', 'aws systems manager', 'ssm', 'システムマネージャー'];
export function isSystemsManagerRoute(id) { return id==='ssm-appconfig'||systemsManagerPages.some(([route]) => route === id); }
export function systemsManagerRouteRegion(hash) {
  if (!isSystemsManagerRoute(serviceFromHash(hash))) return null;
  return new URLSearchParams(hash.split('?')[1] ?? '').get('region') || 'us-east-1';
}

export function systemsManagerHref(id, capabilities, region) {
  if (!systemsManagerPages.some(([page]) => page===id) || !serviceAvailable(id, capabilities)) return null;
  const selected = capabilities?.consoleScope?.region ?? region;
  return '#' + hashForService(id) + (selected ? '?' + new URLSearchParams({region: selected}) : '');
}

export function systemsManagerSections(capabilities, region) {
  return systemsManagerPages.flatMap(([id, en, ja]) => {
    const href = systemsManagerHref(id, capabilities, region);
    return href ? [{id, href, en, ja}] : [];
  });
}

function systemsManagerDiscovery(service, capabilities, search) {
  const eligible = systemsManagerPages.filter(([id]) => serviceAvailable(id, capabilities));
  const productMatch = systemsManagerAliases.includes(search);
  const matches = ([id, , , aliases]) => aliases.includes(search) || searchText(serviceDescriptor(id), capabilities).includes(search);
  // Scoped handoffs retain their existing action label and direct route. At
  // most one SSM tool is exposed, independently of the stored product favorite.
  if (capabilities?.consoleScope) {
    return eligible.some(page => page[0] === service.id && (productMatch || matches(page))) ? service : null;
  }
  if (service.id !== 'ssm' || !eligible.length) return null;
  const page = !search || productMatch ? eligible[0] : eligible.find(([, , , aliases]) => aliases.includes(search)) ?? eligible.find(matches);
  if (!page) return null;
  const targetId = page[0];
  return {...service, targetId, route: hashForService(targetId)};
}

// The VPC create/delete controls need both native operations; a handoff scope
// never shows VPC at all. The server still authorizes every request.
export function vpcLifecycleAvailable(capabilities) {
  const operations = capabilities?.services?.ec2?.operations;
  return !capabilities?.consoleScope && Array.isArray(operations) && ['CreateVpc', 'DeleteVpc'].every(op => operations.includes(op));
}
// Catalog service titles come from capabilities so search finds each one.
function searchText(service, capabilities) {
  const titles = service.id === 'catalog' && Array.isArray(capabilities?.services?.catalog?.services)
    ? capabilities.services.catalog.services.map(entry => entry.title + ' ' + entry.serviceId).join(' ')
    : service.id === 'gcp-catalog' && Array.isArray(capabilities?.gcpCatalog?.apis)
      ? capabilities.gcpCatalog.apis.map(entry => entry.title + ' ' + entry.name).join(' ')
    : service.id === 'azure-arm' && Array.isArray(capabilities?.azureCatalog?.providers)
      ? capabilities.azureCatalog.providers.map(entry => entry.title + ' ' + entry.namespace + ' '
        + (Array.isArray(entry.types) ? entry.types.map(type => type.title).join(' ') : '')).join(' ') : '';
  return (service.label + ' ' + service.keywords + ' ' + titles).normalize('NFKC').toLocaleLowerCase('en');
}
export function servicesForProvider(provider, capabilities, query = '', region = 'us-east-1', browser = {}) {
  const search = String(query).normalize('NFKC').trim().toLocaleLowerCase('en');
  const cloudWatchPane = cloudWatchSearchPanes.find(([,aliases]) => aliases.includes(search))?.[0];
  const found = SERVICES.flatMap(service => {
    if (service.provider !== provider) return [];
    if (service.id === 'cloudwatch') {
      if (cloudWatchPane) return cloudWatchPaneAvailable(cloudWatchPane, capabilities, region, browser)
        ? [{...service, targetId:cloudWatchPane, route:hashForService(cloudWatchPane)}] : [];
      if (!cloudWatchLandingService(capabilities, region, browser)) return [];
      return cloudWatchAliases.includes(search) || searchText(service, capabilities).includes(search) ? [service] : [];
    }
    if (isSystemsManagerRoute(service.id)) {
      const entry = systemsManagerDiscovery(service, capabilities, search);
      return entry ? [entry] : [];
    }
    return !service.product && serviceAvailable(service.id, capabilities)
      && searchText(service, capabilities).includes(search) ? [service] : [];
  });
  if (provider === 'aws' && timestreamCatalogProduct({capabilities, region, query: search})) {
    found.push({...timestreamProduct, href:timestreamCatalogLandingHref(capabilities, region)});
    if (search) return found.filter(service => service.id !== 'catalog');
  }
  const imageBuilderAlias=['ec2 image builder','image builder','imagebuilder','イメージビルダー'].includes(search);
  if (provider==='aws' && (!search||imageBuilderAlias) && imageBuilderDefinitionsAvailable(capabilities,browser.authenticationRequired,region,browser.principal,browser.origin)) {
    found.push({...imageBuilderProduct,href:imageBuilderDefinitionsHref(region)});
    if(imageBuilderAlias)return found.filter(service=>service.id!=='catalog');
  }
  const trailAlias=['cloudtrail','cloud trail','aws cloudtrail','trails','証跡'].includes(search);
  if (provider==='aws' && (!search||trailAlias) && (cloudTrailHistoryOnly(capabilities,region) || cloudTrailTrailsAvailable(capabilities,browser.authenticationRequired,region,browser.principal,browser.origin))) {
    found.push({...cloudTrailProduct,href:cloudTrailTrailsHref(region)});
    if(trailAlias)return found.filter(service=>service.id!=='catalog');
  }
  const kinesisSearch = kinesisDataStreamsAlias(search);
  if (provider === 'aws' && (!search || kinesisSearch) &&
      kinesisDataStreamsAvailable(capabilities,browser.authenticationRequired,region,browser.principal,browser.origin)) {
    found.push({...kinesisProduct,href:kinesisDataStreamsHref(region)});
    if (kinesisSearch) return found.filter(service => service.id !== 'catalog');
  }
  const amplifySearch = amplifyAppsAlias(search);
  if (provider === 'aws' && (!search || amplifySearch) &&
      amplifyAppsAvailable(capabilities,browser.authenticationRequired,region,browser.principal,browser.origin)) {
    found.push({...amplifyProduct,href:amplifyAppsHref(region)});
    if (amplifySearch) return found.filter(service => service.id !== 'catalog');
  }
  if (found.some(service => service.id === 'cloudwatch') && (cloudWatchPane || cloudWatchAliases.includes(search))) {
    return found.filter(service => service.id !== 'catalog');
  }
  // The separate Incident Manager SDK model contains the product's name. It
  // is still searchable explicitly; it is not a second AWS Systems Manager hit.
  if (found.some(service => service.id === 'ssm') && (systemsManagerAliases.includes(search)
      || systemsManagerPages.some(([id, , , aliases]) => serviceAvailable(id, capabilities) && aliases.includes(search)))) {
    return found.filter(service => service.id !== 'catalog');
  }
  return found;
}
export function serviceFromHash(hash) {
  if (!hash || hash === '#' || hash === '#/') return 'home';
  const amplify = amplifyAppsRoute(hash);
  if (amplify !== undefined) return amplify ? amplifyProduct.id : null;
  const kinesis = kinesisDataStreamsRoute(hash);
  if (kinesis !== undefined) return kinesis ? kinesisProduct.id : null;
  const imageBuilder = imageBuilderDefinitionsRoute(hash);
  if(imageBuilder !== undefined)return imageBuilder?'imagebuilder':null;
  const trail = cloudTrailTrailsRoute(hash);
  if(trail !== undefined)return trail?'cloudtrail':null;
  const appConfig = appConfigApplicationsRoute(hash);
  if (appConfig !== undefined) return appConfig ? 'ssm-appconfig' : null;
  const aiOps = cloudWatchAIOpsRoute(hash);
  if (aiOps !== undefined) return aiOps ? 'aiops' : null;
  if (cloudWatchAIOpsLegacyCatalogRoute(hash) === null) return null;
  const path = hash.split('?')[0];
  if (path === '#/cloudwatch/logs' || path === '#/cloudwatch/logs/' || path === '#/logs' || path === '#/logs/') return 'logs';
  if (path === '#/cloudwatch' || path === '#/cloudwatch/') return 'cloudwatch';
  if (path.startsWith('#/cloudwatch/') || path.startsWith('#/logs/')) return null;
  const first = /^#\/([^/?]+)(?:[/?]|$)/.exec(hash)?.[1];
  const aliases = {'session-manager': 'ssm-session', secrets: 'secretsmanager', parameters: 'ssm', stacks: 'cfn', functions: 'lambda', roles: 'iam'};
  const id = aliases[first] ?? first;
  if (id === TIMESTREAM_PRODUCT_ID || id === 'aiops' || id === kinesisProduct.id || id === amplifyProduct.id) return null;
  return id === 'home' || serviceDescriptor(id) ? id : null;
}
export function hashForService(id) { return id === 'home' ? '/home' : serviceDescriptor(id)?.route ?? null; }
