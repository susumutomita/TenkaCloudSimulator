import {amplifyAppsRoute} from './amplify-apps.mjs';
import {appConfigApplicationsRoute} from './appconfig-applications.mjs';
import {cloudTrailTrailsRoute} from './cloudtrail-trails.mjs';
import {hashForService, serviceFromHash} from './console-navigation.mjs';
import {imageBuilderDefinitionsRoute} from './image-builder-definitions.mjs';
import {kinesisDataStreamsRoute} from './kinesis-data-streams.mjs';
import {
  TIMESTREAM_PRODUCT_ID, timestreamCatalogModelFromHash, timestreamCatalogRegionFromHash, timestreamCatalogTableFromHash,
} from './timestream-catalog-route.mjs';

// An audit ledger, not the console's route table or an authorization check.
// Category names follow the scoped AWS Cloud Practitioner taxonomy:
// https://docs.aws.amazon.com/aws-certification/latest/cloud-practitioner-02/clf-02-in-scope-services.html
export const AWS_REVIEWED_NAVIGATION_CATEGORIES = Object.freeze({
  analytics: 'Analytics',
  integration: 'Application Integration',
  'business-applications': 'Business Applications',
  'cloud-financial-management': 'Cloud Financial Management',
  compute: 'Compute',
  containers: 'Containers',
  'customer-enablement': 'Customer Enablement',
  database: 'Database',
  'developer-tools': 'Developer Tools',
  'end-user-computing': 'End User Computing',
  frontend: 'Frontend Web and Mobile',
  iot: 'Internet of Things (IoT)',
  'machine-learning': 'Machine Learning',
  management: 'Management and Governance',
  migration: 'Migration and Transfer',
  networking: 'Networking and Content Delivery',
  security: 'Security, Identity, and Compliance',
  serverless: 'Serverless',
  storage: 'Storage',
});

const route = (id, nativeRead) => Object.freeze({kind: 'route', id, surface: 'dedicated-route', ...(nativeRead ? {nativeRead} : {})});
const model = (id, witness, surface = 'catalog-resource') => Object.freeze({kind: 'model', id, surface, witness});
const product = (id, label, category, primary, ...children) => Object.freeze({id, label, category, primary, children: Object.freeze(children)});
const amplifyAppsRead = Object.freeze({model:'amplify', operations:Object.freeze(['ListApps','GetApp'])});
const kinesisStreamsRead = Object.freeze({model:'kinesis', operations:Object.freeze(['ListStreams','DescribeStreamSummary'])});
const imageBuilderRead = Object.freeze({model: 'imagebuilder', operations: Object.freeze([
  'ListDistributionConfigurations', 'GetDistributionConfiguration', 'ListLifecyclePolicies', 'GetLifecyclePolicy',
])});

// `primary` is the recommended product landing, not a statement that the
// AWS global menu already advertises it. `witness` is one selected operation
// supporting the review, not a claim that it or all related controls were run.
export const AWS_NAVIGATION_COVERAGE = Object.freeze([
  product('athena', 'Amazon Athena', 'analytics', model('athena', 'ListWorkGroups')),
  product('data-pipeline', 'AWS Data Pipeline', 'analytics', model('datapipeline', 'ListPipelines')),
  // https://docs.aws.amazon.com/emr/latest/ManagementGuide/whats-new-in-console.html
  // https://docs.aws.amazon.com/emr/latest/EMR-Serverless-UserGuide/gs-console.html
  product('emr', 'Amazon EMR', 'analytics', model('emr', 'ListSecurityConfigurations'),
    model('emr-containers', 'ListVirtualClusters'), model('emr-serverless', 'ListApplications')),
  product('glue', 'AWS Glue', 'analytics', model('glue', 'GetDatabases')),
  product('managed-flink', 'Amazon Managed Service for Apache Flink', 'analytics', model('kinesisanalyticsv2', 'ListApplications')),
  // https://docs.aws.amazon.com/streams/latest/dev/updating-a-stream.html
  product('kinesis', 'Amazon Kinesis Data Streams', 'analytics', route('kinesis', kinesisStreamsRead), model('kinesis', 'ListStreams')),
  product('opensearch', 'Amazon OpenSearch Service', 'analytics', model('opensearch', 'ListDomainNames'), model('opensearchserverless', 'ListCollections')),
  // https://docs.aws.amazon.com/redshift/latest/mgmt/data-api.html
  product('redshift', 'Amazon Redshift', 'analytics', model('redshift', 'DescribeClusters'), model('redshift-data', 'ListStatements'), model('redshift-serverless', 'ListWorkgroups')),
  // https://docs.aws.amazon.com/iot/latest/developerguide/mqtt.html
  product('iot-core', 'AWS IoT Core', 'iot', model('iot-data', 'ListRetainedMessages')),
  // https://docs.aws.amazon.com/iot/latest/developerguide/jobs-http-device-api.html
  product('iot-device-management', 'AWS IoT Device Management', 'iot', model('iot-jobs-data', 'GetPendingJobExecutions')),

  product('eventbridge', 'Amazon EventBridge', 'integration', model('events', 'ListEventBuses'), model('scheduler', 'ListScheduleGroups'), model('schemas', 'ListRegistries'), model('pipes', 'ListPipes')),
  product('sns', 'Amazon SNS', 'integration', route('sns')),
  product('sqs', 'Amazon SQS', 'integration', route('sqs')),
  product('stepfunctions', 'AWS Step Functions', 'integration', model('stepfunctions', 'ListStateMachines')),
  product('swf', 'Amazon Simple Workflow Service', 'integration', model('swf', 'ListDomains', 'catalog-panel')),
  // https://docs.aws.amazon.com/claude-platform/latest/userguide/workspaces.html
  product('claude-platform', 'Claude Platform on AWS', 'machine-learning', route('claude-platform')),
  product('comprehend-medical', 'Amazon Comprehend Medical', 'machine-learning', model('comprehendmedical', 'ListEntitiesDetectionV2Jobs', 'catalog-panel')),
  // https://docs.aws.amazon.com/elemental-inference/latest/userguide/what-is.html
  product('elemental-inference', 'AWS Elemental Inference', 'machine-learning', model('elementalinference', 'ListFeeds')),
  product('lex', 'Amazon Lex', 'machine-learning', model('lexv2-models', 'ListBots'), model('lexv2-runtime', 'RecognizeText', 'catalog-panel')),
  // https://docs.aws.amazon.com/nova-act/latest/userguide/what-is-nova-act.html
  product('nova-act', 'Amazon Nova Act', 'machine-learning', model('nova-act', 'ListWorkflowDefinitions')),
  product('augmented-ai', 'Amazon Augmented AI', 'machine-learning', model('sagemaker-a2i-runtime', 'ListHumanLoops', 'catalog-panel')),

  product('connect', 'Amazon Connect', 'business-applications', model('connect', 'ListInstances')),
  product('connect-decisions', 'Amazon Connect Decisions', 'business-applications', route('connect-decisions')),
  // https://docs.aws.amazon.com/connecthealth/latest/userguide/what-is-service.html
  product('connect-health', 'Amazon Connect Health', 'business-applications', model('connecthealth', 'ListDomains'), route('connect-health-appointments')),
  product('ses', 'Amazon SES', 'business-applications', model('sesv2', 'ListEmailIdentities')),
  product('supply-chain', 'AWS Supply Chain', 'business-applications', model('supplychain', 'ListInstances')),
  product('chime-sdk', 'Amazon Chime SDK', 'business-applications', model('chime-sdk-meetings', 'GetMeeting', 'catalog-panel'), model('chime-sdk-messaging', 'ListChannels', 'catalog-panel')),
  product('wickr', 'AWS Wickr', 'business-applications', model('wickr', 'ListNetworks')),
  product('end-user-messaging-social', 'AWS End User Messaging Social', 'business-applications', model('socialmessaging', 'ListLinkedWhatsAppBusinessAccounts', 'catalog-panel')),

  product('budgets', 'AWS Budgets', 'cloud-financial-management', model('budgets', 'DescribeBudgets')),
  product('cost-explorer', 'AWS Cost Explorer', 'cloud-financial-management', model('ce', 'GetCostAndUsage', 'catalog-panel')),
  product('savings-plans', 'Savings Plans', 'cloud-financial-management', model('savingsplans', 'DescribeSavingsPlans', 'catalog-panel')),
  // Data Exports contains the Legacy CUR export, but its two simulator
  // model bindings differ in Region and delivery behavior.
  // https://docs.aws.amazon.com/cur/latest/userguide/dataexports-manage.html
  product('data-exports', 'AWS Data Exports', 'cloud-financial-management', model('bcm-data-exports', 'ListExports'),
    model('cur', 'DescribeReportDefinitions')),

  product('batch', 'AWS Batch', 'compute', model('batch', 'DescribeJobDefinitions')),
  product('lightsail', 'Amazon Lightsail', 'compute', model('lightsail', 'GetDisks')),
  product('ec2', 'Amazon EC2', 'compute', route('ec2'), model('ec2', 'DescribeVerifiedAccessInstances')),
  product('elasticbeanstalk', 'AWS Elastic Beanstalk', 'compute', model('elasticbeanstalk', 'DescribeApplications')),
  // https://aws.amazon.com/products/compute/
  product('imagebuilder', 'EC2 Image Builder', 'compute', route('imagebuilder', imageBuilderRead),
    model('imagebuilder', 'ListDistributionConfigurations')),

  product('ecr', 'Amazon Elastic Container Registry', 'containers', model('ecr', 'DescribeRepositories')),
  product('ecs', 'Amazon Elastic Container Service', 'containers', model('ecs', 'ListClusters')),
  product('eks', 'Amazon Elastic Kubernetes Service', 'containers', model('eks', 'ListClusters')),

  // https://docs.aws.amazon.com/repostprivate/latest/userguide/ask-question.html
  product('repostspace-member', 'AWS re:Post Private', 'customer-enablement', route('repostspace-member')),
  product('support', 'AWS Support', 'customer-enablement', route('support')),

  product('dynamodb', 'Amazon DynamoDB', 'database', route('dynamodb')),
  product('elasticache', 'Amazon ElastiCache', 'database', model('elasticache', 'DescribeCacheClusters')),
  product('rds', 'Amazon RDS', 'database', model('rds', 'DescribeDBInstances'),
    model('rds-data', 'ExecuteStatement', 'catalog-bridge')),
  product('neptune-analytics', 'Amazon Neptune Analytics', 'database', model('neptune-graph', 'ListGraphs', 'catalog-panel')),
  // https://docs.aws.amazon.com/timestream/latest/developerguide/console_timestream.html
  product('timestream-liveanalytics', 'Amazon Timestream for LiveAnalytics', 'database', model('timestream-write', 'ListDatabases', 'named-catalog-landing'),
    model('timestream-query', 'Query', 'catalog-bridge')),

  product('cloudshell', 'AWS CloudShell', 'developer-tools', route('cloudshell')),
  product('codebuild', 'AWS CodeBuild', 'developer-tools', model('codebuild', 'ListProjects')),
  // https://docs.aws.amazon.com/codecatalyst/latest/userguide/projects.html
  product('codecatalyst', 'Amazon CodeCatalyst', 'developer-tools', route('codecatalyst')),
  product('codeguru-reviewer', 'Amazon CodeGuru Reviewer', 'developer-tools', model('codeguru-reviewer', 'ListRepositoryAssociations')),
  product('codepipeline', 'AWS CodePipeline', 'developer-tools', model('codepipeline', 'ListPipelines')),
  product('xray', 'AWS X-Ray', 'developer-tools', model('xray', 'GetGroups')),

  product('workspaces-applications', 'Amazon WorkSpaces Applications', 'end-user-computing', model('appstream', 'DescribeAppBlocks')),
  product('workspaces-secure-browser', 'Amazon WorkSpaces Secure Browser', 'end-user-computing', model('workspaces-web', 'ListPortals')),
  // WorkSpaces Core Managed Instances use the Amazon WorkSpaces Instances API
  // (https://docs.aws.amazon.com/workspaces-core/).
  product('workspaces-core', 'Amazon WorkSpaces Core', 'end-user-computing', model('workspaces-instances', 'ListWorkspaceInstances', 'catalog-panel')),

  product('amplify', 'AWS Amplify', 'frontend', route('amplify', amplifyAppsRead), model('amplify', 'ListApps')),

  product('application-autoscaling', 'Application Auto Scaling', 'management', model('application-autoscaling', 'DescribeScalableTargets', 'catalog-panel')),
  product('cloudformation', 'AWS CloudFormation', 'management', route('cfn')),
  // https://docs.aws.amazon.com/marketplace/latest/APIReference/work-with-seller-products.html
  product('marketplace-catalog', 'AWS Marketplace', 'management', model('marketplace-catalog', 'ListEntities', 'catalog-panel'),
    model('marketplace-agreement', 'SearchAgreements', 'catalog-panel'), model('marketplace-entitlement', 'GetEntitlements', 'catalog-panel')),
  // https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-trails.html
  product('cloudtrail', 'AWS CloudTrail', 'management', route('cloudtrail'), model('cloudtrail', 'ListTrails')),
  product('launch-wizard', 'AWS Launch Wizard', 'management', model('launch-wizard', 'ListDeployments', 'catalog-panel')),
  // https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/WhatIsCloudWatchLogs.html
  // https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Investigations-GetStarted-Group.html
  product('cloudwatch', 'Amazon CloudWatch', 'management', route('cloudwatch'), route('logs'),
    model('aiops', 'ListInvestigationGroups')),
  product('compute-optimizer', 'AWS Compute Optimizer', 'management', model('compute-optimizer', 'GetEC2InstanceRecommendations', 'catalog-panel')),
  product('config', 'AWS Config', 'management', model('config', 'ListStoredQueries')),
  // https://docs.aws.amazon.com/controltower/latest/userguide/what-is-control-tower.html
  product('controltower', 'AWS Control Tower', 'management', model('controltower', 'ListEnabledControls', 'catalog-panel'),
    model('controlcatalog', 'ListControls')),
  product('health', 'AWS Health', 'management', model('health', 'DescribeEvents', 'catalog-panel')),
  // https://docs.aws.amazon.com/devops-guru/latest/userguide/working-with-insights.html
  product('devops-guru', 'Amazon DevOps Guru', 'management', model('devops-guru', 'ListInsights', 'catalog-panel')),
  product('devops-agent', 'AWS DevOps Agent', 'management', model('devops-agent', 'ListAgentSpaces')),
  product('organizations', 'AWS Organizations', 'management', model('organizations', 'DescribeOrganization', 'catalog-panel')),
  // The local generic Service catalog (`catalog`) is a tool, not this AWS product.
  product('servicecatalog', 'AWS Service Catalog', 'management', model('servicecatalog', 'ListPortfolios')),
  product('service-quotas', 'Service Quotas', 'management', model('service-quotas', 'ListServices', 'catalog-panel')),
  // https://docs.aws.amazon.com/systems-manager/latest/userguide/
  // https://docs.aws.amazon.com/appconfig/latest/userguide/appconfig-deploying.html
  product('systems-manager', 'AWS Systems Manager', 'management', route('ssm'), route('ssm-documents'),
    route('ssm-inventory'), route('ssm-session'), route('ssm-appconfig'),
    model('appconfig', 'ListApplications'), model('ssm-incidents', 'ListResponsePlans'), model('ssm-contacts', 'ListContacts')),
  product('trusted-advisor', 'AWS Trusted Advisor', 'management', model('trustedadvisor', 'ListRecommendations', 'catalog-panel')),
  product('wellarchitected', 'AWS Well-Architected Tool', 'management', model('wellarchitected', 'ListWorkloads')),

  product('database-migration', 'AWS Database Migration Service', 'migration', model('dms', 'DescribeReplicationSubnetGroups')),
  product('application-migration', 'AWS Application Migration Service', 'migration', model('mgn', 'ListApplications')),
  product('datasync', 'AWS DataSync', 'migration', model('datasync', 'ListLocations', 'catalog-panel')),
  // Discovery retains a distinct SDK model. Its reviewed inventory pane is
  // reached through Migration Hub, not a second card for that same pane.
  // https://docs.aws.amazon.com/application-discovery/latest/userguide/view-servers.html
  product('migration-hub', 'AWS Migration Hub', 'migration', model('mgh', 'ListProgressUpdateStreams', 'catalog-panel'),
    model('discovery', 'DescribeImportTasks', 'catalog-panel')),
  // The AWS documentation home page lists Amazon EVS under Migration and Transfer
  // (https://docs.aws.amazon.com/evs/?icmpid=docs_homepage_migration).
  product('evs', 'Amazon Elastic VMware Service', 'migration', model('evs', 'ListEnvironments', 'catalog-panel')),

  product('apigateway', 'Amazon API Gateway', 'networking', route('apigateway')),
  product('cloudfront', 'Amazon CloudFront', 'networking', route('cloudfront')),
  product('directconnect', 'AWS Direct Connect', 'networking', model('directconnect', 'DescribeDirectConnectGateways')),
  // https://docs.aws.amazon.com/interconnect/latest/userguide/what-is-interconnect.html
  product('interconnect', 'AWS Interconnect', 'networking', model('interconnect', 'ListConnections')),
  product('globalaccelerator', 'AWS Global Accelerator', 'networking', model('globalaccelerator', 'ListAccelerators')),
  // https://docs.aws.amazon.com/r53recovery/latest/dg/routing-control.update.api.html
  product('arc-routing-control', 'Amazon Application Recovery Controller routing control', 'networking', model('route53-recovery-cluster', 'ListRoutingControls')),
  // https://docs.aws.amazon.com/r53recovery/latest/dg/arc-zonal-shift.html
  product('arc-zonal-shift', 'Amazon Application Recovery Controller zonal shift', 'networking', model('arc-zonal-shift', 'ListManagedResources')),
  product('route53', 'Amazon Route 53', 'networking', route('route53')),
  // EC2 and VPC share a local capability key; their product identities differ.
  product('vpc', 'Amazon VPC', 'networking', route('vpc')),

  product('acm', 'AWS Certificate Manager', 'security', model('acm', 'ListCertificates')),
  product('cloudhsm', 'AWS CloudHSM', 'security', model('cloudhsmv2', 'DescribeClusters')),
  product('cognito', 'Amazon Cognito', 'security', route('cognito-idp')),
  // https://docs.aws.amazon.com/continuum/latest/userguide/software-supply-chain.html
  product('continuum', 'AWS Continuum', 'security', model('continuum', 'ListSupplyChainPolicyExceptions')),
  product('directory-service', 'AWS Directory Service', 'security', model('ds', 'DescribeDirectories'), model('ds-data', 'ListUsers')),
  product('iam', 'AWS Identity and Access Management', 'security', route('iam')),
  product('kms', 'AWS Key Management Service', 'security', route('kms')),
  product('network-security-manager', 'AWS Network Security Manager', 'security', model('network-security-manager', 'ListPolicies')),
  product('ram', 'AWS Resource Access Manager', 'security', model('ram', 'GetResourceShares')),
  product('secretsmanager', 'AWS Secrets Manager', 'security', route('secretsmanager')),
  product('securityagent', 'AWS Security Agent', 'security', model('securityagent', 'ListAgentSpaces')),
  product('waf', 'AWS WAF', 'security', route('wafv2')),
  product('payment-cryptography-data', 'AWS Payment Cryptography Data', 'security', model('payment-cryptography-data', 'EncryptData', 'catalog-panel')),

  product('lambda', 'AWS Lambda', 'serverless', route('lambda')),

  product('backup', 'AWS Backup', 'storage', model('backup', 'ListBackupVaults')),
  // https://docs.aws.amazon.com/ebs/latest/userguide/recycle-bin.html
  product('ebs', 'Amazon Elastic Block Store', 'storage', model('ebs', 'ListSnapshotBlocks', 'catalog-panel'), model('rbin', 'ListRules')),
  product('efs', 'Amazon Elastic File System', 'storage', model('efs', 'DescribeFileSystems')),
  product('fsx', 'Amazon FSx', 'storage', model('fsx', 'DescribeFileSystems')),
  product('s3', 'Amazon S3', 'storage', route('s3')),
  product('s3-glacier', 'Amazon S3 Glacier', 'storage', model('glacier', 'ListVaults')),
  product('storagegateway', 'AWS Storage Gateway', 'storage', model('storagegateway', 'ListTapePools')),
]);

const limitation = (model, operation, disposition) => Object.freeze({model, operation, disposition});

// Scoped examples, not an inventory of every unbound native operation.
export const AWS_NAVIGATION_LIMITS = Object.freeze([
  limitation('timestream-write', 'DescribeEndpoints', 'reference-only'),
  limitation('timestream-query', 'DescribeEndpoints', 'reference-only'),
  limitation('athena', 'StartCalculationExecution', 'not-selected'),
  limitation('cloudtrail', 'PutEventSelectors', 'not-selected'),
  limitation('ecr', 'InitiateLayerUpload', 'not-selected'),
  limitation('emr', 'AddInstanceFleet', 'not-selected'),
  limitation('emr-serverless', 'StartJobRun', 'not-selected'),
  limitation('kinesis', 'SplitShard', 'not-selected'),
  limitation('kinesis', 'MergeShards', 'not-selected'),
  limitation('amplify', 'StartJob', 'not-selected'),
  limitation('timestream-query', 'CreateScheduledQuery', 'not-selected'),
  limitation('timestream-influxdb', null, 'model-not-selected'),
]);

const targets = new Map();
for (const {id: productId, label, category, primary, children} of AWS_NAVIGATION_COVERAGE) {
  if (!Object.hasOwn(AWS_REVIEWED_NAVIGATION_CATEGORIES, category)) throw new Error(`Unknown category: ${category}`);
  for (const target of [primary, ...children]) {
    const key = `${target.kind}:${target.id}`;
    if (targets.has(key)) throw new Error(`Duplicate reviewed target: ${key}`);
    targets.set(key, Object.freeze({...target, productId, label, category, primary: target === primary}));
  }
}

export function reviewedAWSNavigationTarget(kind, id) {
  return targets.get(`${kind}:${id}`);
}

const strictRegionalRoutes = new Map([
  ['cloudtrail', cloudTrailTrailsRoute], ['ssm-appconfig', appConfigApplicationsRoute],
  ['imagebuilder', imageBuilderDefinitionsRoute], ['kinesis', kinesisDataStreamsRoute], ['amplify', amplifyAppsRoute],
]);

function regionalDestination(id, href) {
  const region = strictRegionalRoutes.get(id)?.(href)?.region;
  return region && serviceFromHash(href) === id ? {routeId: id, region, href} : null;
}

function observedTarget({id, catalogModel, targetId, route, href}) {
  if (id === TIMESTREAM_PRODUCT_ID) {
    // The displayed product ID is not a registered route or a third SDK
    // model. Only its actual canonical regional Write landing qualifies.
    if (catalogModel !== undefined || targetId !== undefined || route !== undefined ||
        typeof href !== 'string' || serviceFromHash(href) !== 'catalog') return undefined;
    const region = timestreamCatalogRegionFromHash(href), selectedModel = timestreamCatalogModelFromHash(href);
    if (!region || selectedModel !== 'timestream-write' || timestreamCatalogTableFromHash(href) !== undefined ||
        href !== '#/catalog?' + new URLSearchParams({region, service: selectedModel})) return undefined;
    return {target: reviewedAWSNavigationTarget('model', selectedModel),
      landing: {routeId: 'catalog', selectedModel, region, href}};
  }
  if (catalogModel !== undefined) {
    if (typeof catalogModel !== 'string' || id !== 'catalog' && id !== `catalog:${catalogModel}` ||
        targetId !== 'catalog' || typeof route !== 'string' || !route.startsWith('/catalog?') ||
        href !== undefined && href !== '#' + route) return undefined;
    const selected = new URLSearchParams(route.slice('/catalog?'.length)).getAll('service');
    return selected.length === 1 && selected[0] === catalogModel ? {target: reviewedAWSNavigationTarget('model', catalogModel)} : undefined;
  }
  const entry = reviewedAWSNavigationTarget('route', id);
  const target = reviewedAWSNavigationTarget('route', targetId ?? id);
  if (!entry || entry.productId !== target?.productId || strictRegionalRoutes.has(id) && id !== target.id) return undefined;
  if (!strictRegionalRoutes.has(target.id)) {
    return href === undefined || typeof href === 'string' && serviceFromHash(href) === target.id ? {target: entry} : undefined;
  }
  if (route !== undefined && href !== '#' + route) return undefined;
  const landing = regionalDestination(target.id, href);
  return landing ? {target: entry, landing} : undefined;
}

function observedChild({parentId, id, href}) {
  const parent = reviewedAWSNavigationTarget('route', parentId);
  const child = reviewedAWSNavigationTarget('route', id);
  if (!parent?.primary || !child || child.primary || child.productId !== parent.productId || typeof href !== 'string') return null;
  const destination = strictRegionalRoutes.has(id) ? regionalDestination(id, href) :
    serviceFromHash(href) === id && href.split('?')[0] === '#' + hashForService(id) ? {routeId: id, href} : null;
  return destination ? {productId: child.productId, parentId, ...destination} : null;
}

// Examine one set of capability-gated results, either browse or one search.
// A product can have multiple registered resources/routes but one menu entry.
// A grouped result keeps its product id even when targetId is a scoped child.
// Separate sidebar links from top-level browse/search results. Registration
// and native model selection by themselves are not observations of a link.
// This observer never rewrites results or treats a generic catalog hit as a
// discovery path for every model in its capabilities document.
export function auditAWSNavigation({entries = [], childEntries = [], routeIds = [], nativeSelection = {}, categoryIds = []} = {}) {
  const byProduct = new Map(), categoryMismatches = [], unmappedEntries = [], secondaryEntries = [];
  const regionalLandings = [], childLinks = [], unmappedChildIds = new Set();
  let genericCatalogVisible = false;
  for (const entry of entries) {
    if (entry?.provider !== 'aws' || typeof entry.id !== 'string') continue;
    const {id, catalogModel, category} = entry;
    if (id === 'catalog' && catalogModel === undefined) {
      if ((entry.targetId ?? id) === id && (entry.route === undefined || entry.route === '/catalog') &&
          (entry.href === undefined || entry.href === '#/catalog')) genericCatalogVisible = true;
      else unmappedEntries.push(id);
      continue;
    }
    const {target, landing} = observedTarget(entry) ?? {};
    if (!target) {
      unmappedEntries.push(id);
      continue;
    }
    const {productId} = target;
    const matches = byProduct.get(productId) ?? [];
    matches.push(id);
    byProduct.set(productId, matches);
    if (landing) regionalLandings.push({productId, id, ...landing});
    if (!target.primary) secondaryEntries.push({productId, id});
    if (category !== target.category) categoryMismatches.push({productId, id, expected: target.category, actual: category ?? null});
  }
  for (const entry of childEntries) {
    if (entry?.provider !== 'aws' || typeof entry.id !== 'string') continue;
    const link = observedChild(entry);
    if (link) childLinks.push(link);
    else unmappedChildIds.add(entry.id);
  }
  const selected = Object.keys(nativeSelection);
  const modelTargets = [...targets.values()].filter(target => target.kind === 'model');
  return {
    genericCatalogVisible,
    discoveredProducts: [...byProduct.keys()].sort(),
    duplicateProducts: [...byProduct].filter(([, ids]) => ids.length > 1).map(([productId, ids]) => ({productId, ids})),
    secondaryEntries,
    regionalLandings,
    childLinks,
    unmappedChildIds: [...unmappedChildIds].sort(),
    categoryMismatches,
    missingCategoryIds: Object.keys(AWS_REVIEWED_NAVIGATION_CATEGORIES).filter(category => !categoryIds.includes(category)),
    registeredReviewedRoutes: routeIds.filter(id => reviewedAWSNavigationTarget('route', id)).sort(),
    reviewedSelectedModels: modelTargets.filter(({id, witness}) => Object.hasOwn(nativeSelection, id) &&
      Array.isArray(nativeSelection[id]) && nativeSelection[id].includes(witness)).map(target => target.id).sort(),
    missingModelWitnesses: modelTargets.filter(({id, witness}) => !Object.hasOwn(nativeSelection, id) ||
      !Array.isArray(nativeSelection[id]) || !nativeSelection[id].includes(witness)).map(({id, witness}) => ({id, witness})),
    unmappedEntries: [...new Set(unmappedEntries)].sort(),
    unmappedRoutes: [...new Set(routeIds)].filter(id => id !== 'catalog' && !reviewedAWSNavigationTarget('route', id)).sort(),
    unmappedModels: selected.filter(id => !reviewedAWSNavigationTarget('model', id)).sort(),
  };
}
