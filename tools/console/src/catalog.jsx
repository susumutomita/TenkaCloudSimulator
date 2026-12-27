import ECRTagMutability,{ecrTagMutabilityRepository} from './ecr-tag-mutability.jsx';
import TimestreamRecords from './timestream-records.jsx';
import {changesState} from './catalog-writes.mjs';
import {timestreamCatalogAdmission,timestreamCatalogInitialSelection,timestreamCatalogLandingHref,timestreamCatalogTableHref} from './timestream-catalog-route.mjs';
import React,{useCallback,useEffect,useLayoutEffect,useMemo,useRef,useState} from 'react';
import {useLocale} from './i18n.jsx';
import SESMail from './ses-mail.jsx';
import PushMessaging from './push-messaging.jsx';
import {pushPanel} from './push-messaging.mjs';
import AppStreamUsers from './appstream-users.jsx';
import {appStreamUsersPanel} from './appstream-users.mjs';
import SESTemplatePreview from './ses-template-preview.jsx';
import AccountProfile from './account-profile.jsx';
import EKSClusters from './eks-clusters.jsx';
import {eksPanelOperations} from './eks-clusters.mjs';
import RamSharing from './ram-sharing.jsx';
import LicenseAssociations from './license-associations.jsx';
import ArtifactDocuments from './artifact-documents.jsx';
import AuditManager from './auditmanager.jsx';
import {auditManagerAvailable} from './auditmanager.mjs';
import AthenaQueries from './athena-queries.jsx';
import FISExperiments from './fis-experiments.jsx';
import {FIS_OPERATIONS} from './fis-experiments.mjs';
import B2BIJobs from './b2bi-jobs.jsx';
import DataSyncTransfers from './datasync-transfers.jsx';
import MacieJobs from './macie-jobs.jsx';
import {maciePanel} from './macie-jobs.mjs';
import ServiceCatalog from './service-catalog.jsx';
import GameLiftHosting from './gamelift-hosting.jsx';
import MediaPackageOrigins from './mediapackage-origins.jsx';
import SavingsPlans from './savings-plans.jsx';
import ManagedPrometheus from './amp-workspace.jsx';
import LocationTracking from './location-tracking.jsx';
import ForecastImports from './forecast-imports.jsx';
import TelcoNetworkBuilder from './tnb-packages.jsx';
import GameLiftStreamsGroups from './gameliftstreams-groups.jsx';
import OmicsReferences from './omics-references.jsx';
import BackupRecovery from './backup-recovery.jsx';
import ControlTower from './control-tower.jsx';
import HealthEvents from './health-events.jsx';
import TrustedAdvisor from './trusted-advisor.jsx';
import ComputeOptimizer from './compute-optimizer.jsx';
import ManagedBlockchainFabric from './managedblockchain-fabric.jsx';
import ManagedBlockchainInvitations from './managedblockchain-invitations.jsx';
import {fabricOperations, invitationOperations} from './managedblockchain-fabric.mjs';
import CleanRoomsQueries from './cleanrooms-queries.jsx';
import {cleanRoomsOperations} from './cleanrooms-queries.mjs';
import GreengrassV2 from './greengrass-v2.jsx';
import {greengrassOperations} from './greengrass-v2.mjs';
import SimpleWorkflow from './swf-workflows.jsx';
import ConfigRecording from './config-recording.jsx';
import {configPanel} from './config-recording.mjs';
import NeptuneGraphs from './neptune-graphs.jsx';
import {neptuneGraphOperations} from './neptune-graphs.mjs';
import LaunchWizard from './launch-wizard.jsx';
import {lwPanel} from './launch-wizard.mjs';
import MarketplaceCatalog from './marketplace-catalog.jsx';
import {MarketplaceAgreementsPanel} from './marketplace-agreements.jsx';
const marketplaceOperations=['ListEntities','ListChangeSets','StartChangeSet','CancelChangeSet'];
import SocialMessaging from './social-messaging.jsx';
const socialOperations=['ListLinkedWhatsAppBusinessAccounts','GetLinkedWhatsAppBusinessAccount'];
const swfOperations=['ListDomains','ListOpenWorkflowExecutions','ListClosedWorkflowExecutions','GetWorkflowExecutionHistory','RegisterDomain','StartWorkflowExecution','TerminateWorkflowExecution'];
import LightsailRecords from './lightsail-records.jsx';
import EmrClusters from './emr-clusters.jsx';
import IoTJobs from './iot-jobs.jsx';
import {iotJobsOperations} from './iot-jobs.mjs';
import {emrOperations} from './emr-clusters.mjs';
import DocDBLifecycle from './docdb-lifecycle.jsx';
import {panelOperations as docdbOperations} from './docdb-lifecycle.mjs';
import LexConversation from './lex-conversation.jsx';
import {panelOperations as lexOperations} from './lex-conversation.mjs';
import DataPipelinePanel from './datapipeline.jsx';
import SMSMessaging from './sms-messaging.jsx';
import DevOpsGuruPanel from './devops-guru.jsx';
import {devopsGuruPanel} from './devops-guru.mjs';
import EFSFileSystems from './efs-file-systems.jsx';
import SecurityLakePanel from './security-lake.jsx';
import {securityLakeOperations} from './security-lake.mjs';
import DmsReplication from './dms-replication.jsx';
import {dmsOperations} from './dms-replication.mjs';
import StorageGatewayPanel from './storagegateway.jsx';
import A2IHumanLoops from './a2i-human-loops.jsx';
import EmulatorResources from './emulator-resources.jsx';
import {emulatorList} from './emulator-resources.mjs';
import {a2iOperations} from './a2i-human-loops.mjs';
import RedshiftStatements,{redshiftDataOperations} from './redshift-data.jsx';
import DataZoneCatalog from './datazone-catalog.jsx';
import ResourceSearch from './resource-explorer-search.jsx';
import ChatbotNotifications from './chatbot-notifications.jsx';
import MQBrokers from './mq-brokers.jsx';
import SiteWiseAssets from './sitewise-assets.jsx';
import ElastiCacheCaches from './elasticache-caches.jsx';
import {panelOperations as elastiCacheOperations} from './elasticache-caches.mjs';
import MemoryDBClusters from './memorydb-clusters.jsx';
import CloudSearchIndex from './cloudsearch-domain.jsx';
import OpenSearchIndexes from './opensearch.jsx';
import QBusinessDocuments from './qbusiness-documents.jsx';
import {OPERATIONS as qBusinessOperations} from './qbusiness-documents.mjs';
import DataExchangeAssets from './dataexchange-assets.jsx';
import {dataExchangeAvailable} from './dataexchange-assets.mjs';
import ArcRoutingControls from './arc-routing.jsx';
import CodeGuruProfiles from './codeguru-profiler.jsx';
import TwinMakerEntities from './iottwinmaker.jsx';
import AppRunnerServices from './apprunner-services.jsx';
import ECSWorkloads from './ecs-workloads.jsx';
import {ecsOperations} from './ecs-workloads.mjs';
import IVSChannels from './ivs-channels.jsx';
import {ivsOperations} from './ivs-channels.mjs';
import {appRunnerOperations} from './apprunner-services.mjs';
import {arcOperations} from './arc-routing.mjs';
import XRayTraces from './xray-traces.jsx';
import IoTCertificates from './iot-certificates.jsx';
import {iotCertificateOperations} from './iot-certificates.mjs';
import MediaConnectFlows from './mediaconnect-flows.jsx';
import {mcFlowOperations} from './mediaconnect-flows.mjs';
import IncidentManager from './incident-manager.jsx';
import ShieldSubscription from './shield-subscription.jsx';
import GlobalAcceleratorListeners from './global-accelerator.jsx';
import DeviceFarmPools from './devicefarm-pools.jsx';
import {dfOperations, dfRegion} from './devicefarm-pools.mjs';
import OdbClusters from './odb-clusters.jsx';
import {odbOperations} from './odb-clusters.mjs';
import {gaOperations, gaRegion} from './global-accelerator.mjs';
import MediaTailorPlayback from './mediatailor-playback.jsx';
import {mtOperations} from './mediatailor-playback.mjs';
import FirewallManager from './firewall-manager.jsx';
import SecurityHubFindings from './securityhub-findings.jsx';
import CloudWANPanel from './cloud-wan.jsx';
import {cwanOperations} from './cloud-wan.mjs';
import NetworkFirewalls from './network-firewall.jsx';
import {nfOperations} from './network-firewall.mjs';
import EventDeliveries from './event-deliveries.jsx';
import UserNotifications from './user-notifications.jsx';
import DSQLCluster from './dsql-cluster.jsx';
import DeadlineJobs from './deadline-jobs.jsx';
import {deadlineJobOperations} from './deadline-jobs.mjs';
import {dsqlPanelOperations} from './dsql-cluster.mjs';
import LustreSettings from './fsx-lustre.jsx';
import {lustreSettings} from './fsx-lustre.mjs';
import PCSCluster from './pcs-cluster.jsx';
import {pcsPanelOperations} from './pcs-cluster.mjs';
import DlmSchedules from './dlm-schedules.jsx';
import AutoScalingGroups from './autoscaling-groups.jsx';
import {groupOperations as autoScalingGroupOperations} from './autoscaling-groups.mjs';
import GlueJobRuns from './glue-job-runs.jsx';
import ImageBuilderBuilds from './imagebuilder-builds.jsx';
import {imageBuilderService} from './imagebuilder-builds.mjs';
import MedicalImagingImageSets from './medicalimaging-imagesets.jsx';
import {medicalImagingService} from './medicalimaging-imagesets.mjs';
import ThinClientEnvironments from './thinclient-environments.jsx';
import {thinClientService} from './thinclient-environments.mjs';
import EntityResolution from './entity-resolution.jsx';
import PersonalizeWorkflow from './personalize.jsx';
import PollyLexicons from './polly-lexicons.jsx';
import GuardDutyFindings from './guardduty-findings.jsx';
import OutpostsSites from './outposts-sites.jsx';
import WorkMailUsers from './workmail-users.jsx';
import {workMailPanel} from './workmail-users.mjs';
import DetectiveMembers from './detective-members.jsx';
import PaymentCryptography, {PaymentCryptographyData} from './payment-cryptography.jsx';
import {PAYMENT_OPERATIONS} from './payment-cryptography.mjs';
import KeyspacesSchema from './keyspaces-schema.jsx';
import IdentityCenterAssignments from './identitycenter-assignments.jsx';
import OutpostsAssets from './outposts-assets.jsx';
import SageMakerStudio from './sagemaker-studio.jsx';
import CodeBuildBuilds from './codebuild-builds.jsx';
import {codeBuildPanel} from './codebuild-builds.mjs';
import BuildActivity from './build-activity.jsx';
import CloudDirectoryGraph from './clouddirectory-graph.jsx';
import {cloudDirectoryPanel} from './clouddirectory-graph.mjs';
import ComprehendClassification from './comprehend-classification.jsx';
import BraketTasks from './braket-tasks.jsx';
import SecureBrowser from './secure-browser.jsx';
import FlinkApplications from './flink-applications.jsx';
import CodeDeployDeployments from './codedeploy-deployments.jsx';
import {codeDeployPanel} from './codedeploy-deployments.mjs';
import {flinkPanel} from './flink-applications.mjs';
import ComprehendMedicalJobs from './comprehendmedical-jobs.jsx';
import Aurora from './aurora.jsx';
import {auroraPanel} from './aurora.mjs';
import MediaLiveSchedule from './medialive-schedule.jsx';
import {schedulePanel} from './medialive-schedule.mjs';
import AgentCoreRuntimes from './agentcore-runtimes.jsx';
import {agentCorePanel} from './agentcore-runtimes.mjs';
import {medicalPanel} from './comprehendmedical-jobs.mjs';
import ChimeSDK from './chime-sdk.jsx';
import {chimePanel} from './chime-sdk.mjs';
import EVSEnvironments from './evs-environments.jsx';
import MGNServers from './mgn.jsx';
import {mgnPanel} from './mgn.mjs';
import M2ApplicationVersions from './m2-versions.jsx';
import {OPERATIONS as m2VersionOperations} from './m2-versions.mjs';
import {evsPanel} from './evs-environments.mjs';
import AppConfigRollout from './appconfig-rollout.jsx';
import {DevOpsInvestigations} from './devops-investigations.jsx';
import ConnectTasks from './connect-tasks.jsx';
import {connectPanel} from './connect-tasks.mjs';
import WorkSpacesNative from './workspaces-native.jsx';
import {wspPanel} from './workspaces-native.mjs';
import WorkspacesInstances from './workspaces-instances.jsx';
import {wsiPanel} from './workspaces-instances.mjs';
import QuickSightPanel from './quicksight-panel.jsx';
import {quickSightPanel} from './quicksight-panel.mjs';
import NetworkSecurityManager from './network-security-manager.jsx';
import {nsmPanel} from './network-security-manager.mjs';
import {LensLibrary,WorkloadReview} from './wellarchitected-review.jsx';
import AppStreamAppBlockForm from './appstream-app-block.jsx';
import ResourceGroupMembers from './resource-group-members.jsx';
import BudgetUsage from './budget-usage.jsx';
import BatchJobDefinitionForm from './batch-job-definition-form.jsx';
import BatchQueueEnvironments,{BatchQueueForm} from './batch-queue-environments.jsx';
import {batchQueuePanel} from './batch-queue-environments.mjs';
import {batchDefinitionARN,batchDefinitionOperations,isBatchJobDefinition} from './batch-job-definitions.mjs';
import CodeCommitContent from './codecommit-content.jsx';
import CodePipelineStages from './codepipeline-stages.jsx';
import CodePipelineExecutions from './codepipeline-executions.jsx';
import {executionsAvailable as codePipelineExecutionsAvailable} from './codepipeline-executions.mjs';
import {codePipelineIdentity,codePipelineStages,codePipelineStagesAvailable} from './codepipeline-stages.mjs';
import CloudMapInstances from './cloud-map-instances.jsx';
import BeanstalkEnvironments, {BeanstalkTemplates} from './beanstalk-environments.jsx';
import Cloud9Memberships from './cloud9-memberships.jsx';
import KendraDocuments from './kendra-documents.jsx';
import RePostAccess from './repostspace-access.jsx';
import {rePostTarget} from './repostspace-access.mjs';
import AppFabricDestinations from './appfabric-destinations.jsx';
import TransferPrincipals from './transfer-principals.jsx';
import {transferServer} from './transfer-principals.mjs';
import WirelessDevices from './iotwireless-devices.jsx';
import {wirelessDevicePanel} from './iotwireless-devices.mjs';
import {appFabricIngestion} from './appfabric-destinations.mjs';
import LatticeAccess from './vpc-lattice.jsx';
import {latticeTarget} from './vpc-lattice.mjs';
import {FraudDetectorLogic,FraudModels} from './fraud-detector.jsx';
import {fraudDetector,fraudEventType} from './fraud-detector.mjs';
import CodeArtifactPackages from './codeartifact-packages.jsx';
import ServerlessRepoVersions from './serverlessrepo-versions.jsx';
import {serverlessRepoApplication} from './serverlessrepo-versions.mjs';
import ResilienceHubVersions from './resiliencehub-versions.jsx';
import {resilienceHubApp} from './resiliencehub-versions.mjs';
import {codeArtifactRepository} from './codeartifact-packages.mjs';
import VerifiedPermissionsCheck from './verified-permissions.jsx';
import MwaaCapacity from './mwaa-environment.jsx';
import GrafanaWorkspace from './grafana-workspace.jsx';
import {grafanaWorkspace} from './grafana-workspace.mjs';
import {mwaaEnvironment} from './mwaa-environment.mjs';
import MwaaDags from './mwaa-dags.jsx';
import SecurityIRCaseActions from './security-ir-cases.jsx';
import {caseOperations} from './security-ir-cases.mjs';
import GlacierJobs from './glacier-jobs.jsx';
import AppSyncResolvers from './appsync-resolvers.jsx';
import {appSyncAPI} from './appsync-resolvers.mjs';
import SignerJobs from './signer-jobs.jsx';
import {signerProfile} from './signer-jobs.mjs';
import {glacierVault} from './glacier-jobs.mjs';
import PrivateCAAuthority from './private-ca.jsx';
import AcmCertificate from './acm-certificate.jsx';
import AppFlowRuns from './appflow-runs.jsx';
import FleetWiseCampaign from './fleetwise-campaigns.jsx';
import {campaignNamed,fleetWiseCampaignOperations} from './fleetwise-campaigns.mjs';
import {acmCertificateOperations,acmListInput} from './acm-certificate.mjs';
import {privateCAOperations} from './private-ca.mjs';
import MigrationHub from './migration-hub.jsx';
import {membershipOperations} from './cloud9-memberships.mjs';
import {kendraDocumentOperations} from './kendra-documents.mjs';
import {environmentOperations as beanstalkOperations, templateOperations as beanstalkTemplateOperations} from './beanstalk-environments.mjs';
import {contentOperations} from './codecommit-content.mjs';
import Organizations from './organizations.jsx';
import ServiceQuotas from './service-quotas.jsx';
import CostExplorer from './cost-explorer.jsx';
import CloudControl,{cloudControlAvailable} from './cloud-control.jsx';
import ApplicationAutoScaling from './application-autoscaling.jsx';
import {operations as applicationScalingOperations} from './application-autoscaling.mjs';
import ConductorGroupReport from './conductor-group-report.jsx';
import {quotaConsoleAvailable} from './service-quotas.mjs';
import FirehoseRecords from './firehose-records.jsx';
import KinesisVideoMedia from './kinesis-video-media.jsx';
import {currentStream} from './kinesis-video-media.mjs';
import KinesisStreamRecords from './kinesis-stream-records.jsx';
import KinesisVideoRetention from './kinesis-video-retention.jsx';
import {isKinesisVideoRetention,kinesisRetentionEdit,kinesisRetentionUpdate} from './kinesis-video-retention.mjs';
import {appStreamAppBlockDetailInput,isAppStreamAppBlock} from './appstream-app-block.mjs';
import {decodeQuery,queryBody} from './catalog-query.mjs';
import {ancestorInput,catalogAncestry,catalogParent,example,fromWire,parseComplex,parseTagLines,rowParents,tagPairs,tagShape,tagValue,toWire,unlistedParents} from './catalog-input.mjs';
import {humanize,matches,phrase,pickColumns,plural,tableShape} from './catalog-names.mjs';
import BreadcrumbGroup from '@cloudscape-design/components/breadcrumb-group';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import ExpandableSection from '@cloudscape-design/components/expandable-section';
import Pagination from '@cloudscape-design/components/pagination';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import TextFilter from '@cloudscape-design/components/text-filter';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Tabs from '@cloudscape-design/components/tabs';
import Textarea from '@cloudscape-design/components/textarea';
import Toggle from '@cloudscape-design/components/toggle';

// Generic console for the model-driven catalog. Every request uses the
// service's actual native wire protocol; the descriptor only says how.
// Inputs are keyed by official member names; the wire uses each member's
// serialized locationName, exactly as SDKs send it.
export function buildCatalogRequest(service,op,input,region){
 // Global Accelerator serves its whole API from us-west-2 only.
 if(service.model==='globalaccelerator')region=gaRegion;
 // Device Farm serves its whole API from us-west-2 only.
 if(service.model==='devicefarm')region=dfRegion;
 // Query: a form POST to / named by the signing scope, as botocore sends it.
 if(service.protocol==='query')return {path:'/',options:{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded; charset=utf-8','X-Simulator-Service':service.signingName,'X-Simulator-Region':region},body:queryBody(service,op,input)}};
 if(service.protocol==='json'){const body={};for(const member of op.members)if(member.name in input)body[member.locationName||member.name]=member.shape?toWire(service.inputShapes,member.shape,input[member.name]):input[member.name];
  return {path:'/',options:{method:'POST',headers:{'Content-Type':'application/x-amz-json-'+service.jsonVersion,'X-Amz-Target':service.targetPrefix+'.'+op.name,'X-Simulator-Region':region},body:JSON.stringify(body)}}}
 let [path,queryText]=op.uri.split('?');const query=new URLSearchParams(queryText||'');const body={};
 const headers={'X-Simulator-Service':service.signingName,'X-Simulator-Region':region};
 for(const member of op.members){
  if(!(member.name in input))continue;const value=input[member.name];const wire=member.locationName||member.name;
  if(member.location==='uri')path=path.replace('{'+wire+'+}',String(value).split('/').map(encodeURIComponent).join('/')).replace('{'+wire+'}',encodeURIComponent(String(value)));
  else if(member.location==='querystring')(Array.isArray(value)?value:[value]).forEach(item=>query.append(wire,String(item)));
  else if(member.location==='header')headers[wire]=String(value);
  else body[wire]=member.shape?toWire(service.inputShapes,member.shape,value):value;
 }
 const search=query.toString();const hasBody=Object.keys(body).length>0;
 if(hasBody)headers['Content-Type']='application/json';
 return {path:path+(search?'?'+search:''),options:{method:op.method,headers,...(hasBody?{body:JSON.stringify(body)}:{})}};
}

// A read can return editable members beside its resource wrapper, including
// the body of a Network Firewall policy. Keep its token separately so it is
// never an editable field. Kinesis Video returns the version inside its wrapper.
export function catalogReadSnapshot(read,resource,out){
 const value=read.wrapper?out[read.wrapper]:out;
 if(!value||!resource.tokenWire)return {value};
 const token=value[resource.tokenWire]??out[resource.tokenWire];
 if(!read.wrapper)return {value,token};
 const editable=resource.operations.update?.editable||[];
 const siblings=Object.fromEntries(editable.filter(key=>key!==resource.tokenWire&&!(key in value)&&Object.hasOwn(out,key)).map(key=>[key,out[key]]));
 return {value:{...value,...siblings},token};
}

// Use exactly the version read when this editor opened. Never fetch a new
// version on Save or retry with it: that would overwrite a newer change.
export function catalogUpdateInput(op,identity,changes,token){
 if(!op.token)return {...identity,...changes};
 const member=op.members?.find(m=>m.name===op.token);
 const valid=member?.type==='string'?typeof token==='string'&&token.trim()!==''
  :['integer','long'].includes(member?.type)&&Number.isSafeInteger(token);
 return valid?{...identity,...changes,[op.token]:token}:null;
}

// Form members: scalars, string lists, and complex members whose official
// input shape the descriptor publishes (tags as key=value lines, other
// structures, maps and lists of structures as validated JSON values).
const SCALARS=['string','integer','long','float','double','boolean','timestamp','blob'];
export function formMembers(op,skip){
 return (op?.members||[]).filter(m=>!skip.has(m.name)&&(SCALARS.includes(m.type)||m.type==='list'&&m.element==='string'||!!m.shape));
}

// offeredMembers are the members that decide what the deletion of this item
// does (for example whether it takes a final backup), as its operation offers.
export function offeredMembers(op,item){
 return (op?.members||[]).filter(m=>op.offer?.includes(m.name)&&item?.[m.name]);
}

// control names how a member is edited.
export function control(service,member){
 if(member.shape)return tagShape(service?.inputShapes,member.shape)?'tags':'json';
 if(member.type==='boolean')return 'toggle';
 // A PEM key spans lines, which a one-line field would join.
 return member.enum?'enum':member.type==='string'&&/KeyMaterial$/.test(member.name)?'lines':'text';
}

export function convertField(member,text,service){
 if(member.shape){const form=tagShape(service?.inputShapes,member.shape);return form?tagValue(form,parseTagLines(text)):parseComplex(service?.inputShapes,member,text)}
 if(member.type==='boolean')return text===true;
 if(member.type==='integer'||member.type==='long'){const n=Number(text);if(String(text).trim()===''||!Number.isInteger(n))throw Error(member.name+' must be an integer.');return n}
 if(member.type==='float'||member.type==='double'){const n=Number(text);if(String(text).trim()===''||!Number.isFinite(n))throw Error(member.name+' must be a number.');return n}
 if(member.type==='list')return String(text).split(',').map(s=>s.trim()).filter(Boolean);
 return String(text);
}

// formInput converts the values of a form, and reports problems at their fields.
// An edit form has initial values and sends the members that changed. An update
// that replaces the resource removes what the request leaves out: it gets every
// value, and leaves out a field that was emptied. clears names the only fields
// for which another update does that.
export function formInput(service,members,values,{initial,replaces,clears=[],t=en=>en}={}){
 const input={},problems={};let changed=false;
 for(const member of members){
  const raw=values[member.name],before=initial?.[member.name],blank=raw===undefined||raw==='',removes=replaces||clears.includes(member.name);
  if(initial&&raw===before&&!member.required&&(blank||!removes))continue;
  if(blank){
   if(member.required)problems[member.name]=t('Required.','必須です。');
   else if(removes)changed=true;
   else if(initial)problems[member.name]=t('Clearing a value is not supported here; use an SDK.','ここでは値を空にできません。SDK を使ってください。');
   continue;
  }
  try{input[member.name]=convertField(member,raw,service);changed=changed||raw!==before}catch(e){problems[member.name]=e.message}
 }
 return {input,problems,changed};
}

// fieldText renders a current value as the text its control edits, so an
// update form starts from the resource as the service last described it. An
// optional toggle without a value stays blank: it is off, and nothing is sent.
export function fieldText(service,member,value,reads){
 if(value===undefined||value===null)return member.type==='boolean'&&member.required?false:'';
 const kind=control(service,member);
 if(kind==='tags')return tagPairs(value).map(([k,v])=>k+'='+v).join('\n');
 if(kind==='json')return JSON.stringify(fromWire(service.inputShapes,member.shape,value,reads),null,2);
 if(kind==='toggle')return value===true;
 if(Array.isArray(value))return value.join(', ');
 return typeof value==='object'?'':String(value);
}

// editValues starts the form of an update from the resource as its read returned
// it, also where the read gives a member another name, or where one member holds
// the whole resource (Data Exports Export).
export function editValues(service,op,members,current){
 return Object.fromEntries(members.map(m=>[m.name,fieldText(service,m,m.name===op.from?current:current[op.reads?.[m.name]||m.locationName||m.name],op.reads)]));
}

// resourceARN is the described ARN, or the simulator's ARN template filled
// for a resource whose shape carries none (Redshift parameter groups).
export function resourceARN(service,resource,value,region){
 if(!value)return '';
 if(value[resource.arnWire])return value[resource.arnWire];
 if(!resource.arnTemplate)return '';
 const name=value[resource.nameWire],id=value[resource.idWire]??name;
 if(!name&&!id)return '';
 return resource.arnTemplate.replaceAll('{partition}','aws').replaceAll('{region}',service.global?'':region).replaceAll('{account}',service.account).replaceAll('{name}',name??id).replaceAll('{id}',id);
}

// tagTarget is the identity a tag operation takes: the resource's ARN, or the
// ID or name that its lookup member's official pattern accepts.
export function tagTarget(service,resource,value,region,op){
 const values=[resourceARN(service,resource,value,region),value?.[resource.idWire],value?.[resource.nameWire]].filter(Boolean);
 const member=(op.members||[]).find(m=>m.name===op.lookup);
 if(member?.pattern){try{const re=new RegExp('^(?:'+member.pattern+')$');const hit=values.find(v=>re.test(String(v)));if(hit!==undefined)return hit}catch{/* An RE2-only pattern keeps the ARN. */}}
 return values[0]||'';
}

const isScalar=v=>v===null||['string','number','boolean'].includes(typeof v);
const display=v=>typeof v==='number'&&v>1e9&&v<1e11?new Date(v*1000).toISOString():Array.isArray(v)?v.join(', '):String(v);

// The official name is shown under a derived label only when they differ.
const official=name=>humanize(name)===name?undefined:<span className="catalog-key">{name}</span>;

// Form fields put the resource's name first, then required members, then
// the optional ones, each group in official-name order.
export function fieldOrder(members,resource){
 const rank=m=>m.name===resource?.nameMember?0:m.required?1:2;
 return [...members].sort((a,b)=>rank(a)-rank(b)||(a.name<b.name?-1:a.name>b.name?1:0));
}

// Each resource kind and member keeps its official name beside the derived
// label wherever a user maps it to the API or an SDK.
function Official({name}){return <Box variant="small" color="text-body-secondary"><span className="catalog-key">{name}</span></Box>}

function resourceGroupDetail(service, resource, detail, region) {
  if (service?.model !== 'resource-groups' || resource?.kind !== 'group' ||
      !['GetGroupQuery', 'UpdateGroupQuery', 'ListGroupResources'].every(op => service.operations.includes(op))) return false;
  return !!detail?.Name && detail.GroupArn === 'arn:aws:resource-groups:' + region + ':' + service.account + ':group/' + detail.Name;
}

export function catalogResource(service,kind){
 const resources=service?.resources||[];
 const selected=kind||(service?.model==='mq'?'broker':service?.model==='appstream'?'appBlock':'');
 return resources.find(r=>r.kind===selected)||resources[0];
}

export default function CatalogView(props){
 const {t}=useLocale();
 const {region,capabilities,initialTimestreamModel:model,initialTimestreamTable:resource}=props;
 const scope=timestreamCatalogAdmission({capabilities,region,model,resource});
 if(scope==='invalid')return <Alert type="error">{t('The catalog service link is invalid. Open the service again from search.','カタログサービスへのリンクが無効です。検索から開き直してください。')}</Alert>;
 if(scope==='unavailable')return <Alert type="info">{t('The regional Timestream view is unavailable.','リージョンの Timestream ビューは利用できません。')}</Alert>;
 // Do not mount the catalog effects for a refused selection. A changed
 // named bookmark also gets fresh descriptor, table and record state.
 return <CatalogViewBody key={scope==='named'?JSON.stringify([model,resource,region]):'catalog'} {...props}/>;
}

function CatalogViewBody({region,request:nativeRequest,mediaRequest:rawRequest,ecrNativeRequest,ecrSettingsRequest,authenticationRequired,principal,catalog,onSaving,capabilities,initialTimestreamModel,initialTimestreamTable,initialAIOpsCatalog}){
 const {t}=useLocale();
 // The writes in flight that were sent through this view, by the list, a form
 // or a panel of the service. Some panels do not report their own.
 const [held,setHeld]=useState(false),writes=useRef(0),panelBusy=useRef(false),alive=useRef(true),writer=useRef(null);
 // The parent stays locked while any of them is open. After the view has gone,
 // nothing of it may hold the lock.
 const settle=useCallback(()=>onSaving(alive.current&&(writes.current>0||panelBusy.current||writer.current!==null)),[onSaving]);
 const holding=useCallback(send=>async(path,options)=>{
  if(!changesState(path,options))return send(path,options);
  writes.current++;setHeld(true);settle();
  try{return await send(path,options)}
  finally{writes.current--;if(alive.current){setHeld(writes.current>0);settle()}}
 },[settle]);
 const request=useMemo(()=>holding(nativeRequest),[holding,nativeRequest]);
 // For the panels that read the status and the bytes of an answer themselves.
 const directRequest=useMemo(()=>holding(rawRequest),[holding,rawRequest]);
 // Capabilities list compact summaries; the full native descriptors are
 // served separately so the capability document stays bounded.
 const named=initialTimestreamModel!==undefined;
 const namedAuthority=useMemo(()=>named?{capabilities,region,request}:null,[named,capabilities,region,request]);
 const [discovery,setDiscovery]=useState(null);
 const currentDiscovery=discovery?.authority===namedAuthority?discovery:null;
 const services=currentDiscovery?.services??null,descriptorError=currentDiscovery?.error;
 const namedReady=!named||currentDiscovery?.admitted===true;
 const [model,setModel]=useState(initialTimestreamModel??(initialAIOpsCatalog?'aiops':'')),[kind,setKind]=useState(initialTimestreamTable==='table'?'table':'');
 // The owner follows from the selection of this render, so that a service of
 // the AWS Emulator never starts a read of the simulator.
 const delegated=emulatorList(capabilities,'catalog',model),delegatedWhole=!!delegated&&!delegated.partial;
 const [parents,setParents]=useState([]),[parent,setParent]=useState(''),[items,setItems]=useState([]),[next,setNext]=useState('');
 const [grandparents,setGrandparents]=useState([]),[grandparent,setGrandparent]=useState('');
 // Until the first load of a selection ends, there is no count to show.
 const [counted,setCounted]=useState(false);
 // page is the view: list, create, detail or edit (as an AWS console's
 // resource list, create page and resource page).
 const [page,setPage]=useState('list'),[detail,setDetail]=useState(null),[tags,setTags]=useState(null),[form,setForm]=useState({});
 const [loading,setLoading]=useState(false),[writing,setBusy]=useState(false),[panelPending,setPanelPending]=useState(false),[error,setError]=useState(''),[loadError,setLoadError]=useState(''),[notice,setNotice]=useState(''),[confirm,setConfirm]=useState(null);
 // The listed row a detail page shows, the open edit form (current values
 // and the values it started from), per-field problems and new-tag fields.
 const [selected,setSelected]=useState(null),[editing,setEditing]=useState(null),[fieldErrors,setFieldErrors]=useState({}),[tagForm,setTagForm]=useState({key:'',value:''});
 const [chosen,setChosen]=useState([]),[filter,setFilter]=useState(''),[pager,setPager]=useState({tokens:[''],index:0}),[scope,setScope]=useState({});
 const [deregisterTarget,setDeregisterTarget]=useState(null);
 // The queue that the form created last, and whether the panel of the queues
 // holds an order that is not saved. Leaving the panel would drop it.
 const [createdQueue,setCreatedQueue]=useState(''),[queueDraft,setQueueDraft]=useState(false);
 const [pipelineRead,setPipelineRead]=useState(null),pipelineList=useRef(null),pipelineScopeRef=useRef(null);
 const revision=useRef(0),currentNamedAuthority=useRef(null);
 // The work of the service's own panel, a read or a write, keeps the picker and
 // the actions of the list disabled. The panel stays on the page when the
 // resource tab moves, so only a write of this view holds the tabs. The Amazon
 // MQ brokers are the content of their tab, which their work holds too. A service
 // with two panels shares one flag, which the panel that ends first clears; a
 // write of the other one is still held.
 const busy=writing||panelPending||held||queueDraft;
 const onPanelPending=useCallback(value=>{panelBusy.current=value;if(alive.current)setPanelPending(value);settle()},[settle]);
 const service=namedReady?(services||[]).find(s=>s.model===model):undefined;
 const namedTable=initialTimestreamTable==='table'&&model===initialTimestreamModel&&kind==='table';
 const selectedResource=service?.resources?.find(r=>r.kind===(kind||(service?.model==='appstream'?'appBlock':'')));
 const legacyAIOpsSelected=initialAIOpsCatalog===true&&model==='aiops';
 const legacyAIOpsGroup=legacyAIOpsSelected?service?.resources?.find(r=>r.kind==='investigationGroup'&&r.operations?.list):undefined;
 // A legacy named bookmark must never fall back to another resource or
 // service when its advertised investigation group no longer exists.
 const resource=legacyAIOpsSelected?legacyAIOpsGroup&&(selectedResource||legacyAIOpsGroup):(namedTable?selectedResource:catalogResource(service,kind));
 const brokerTab=service?.model==='mq'&&resource?.kind==='broker',tabPending=brokerTab&&panelPending;
 const legacyAIOpsReady=!!legacyAIOpsGroup;
 // Bind the derived view to the existing native list and detail reads,
 // including transport/identity changes before passive list refresh.
 const pipelineScope=useMemo(()=>codePipelineStagesAvailable(service,resource)?{}:null,
  [service,resource,region,request,principal,catalog?.descriptors]);
 function lockCustomReview(){
  if(busy||writer.current)return null;
  const owner=beginCatalogWrite();setBusy(true);
  return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)};
 }
 const appBlock=isAppStreamAppBlock(service,resource),batchDefinition=isBatchJobDefinition(service,resource),batchQueue=batchQueuePanel(service,resource);
 const batchOperations=batchDefinitionOperations(service,resource);
 const batchARN=item=>batchDefinitionARN(service,resource,item,region);
 const deregisterARN=item=>batchOperations.deregister&&batchOperations.describe&&item?.status==='ACTIVE'?batchARN(item):'';
 const parentOwner=catalogParent(service,resource,services),parentResource=parentOwner?.resource??null;
 // A parent listed under its own parent is chosen within a grandparent,
 // which every operation of the resource also names.
 const ancestry=catalogAncestry(service,resource,services);
 // Required list members other than the parent and page token select what
 // the official list returns (ListControls controlType, GetResourceShares
 // resourceOwner): enums become a selector, page sizes use their maximum
 // and other strings are asked for before listing.
 const listOp=resource?.operations.list;
 const scopeMembers=(listOp?.members||[]).filter(m=>m.required&&m.name!==listOp.parent&&m.name!==ancestry?.member&&m.name!==listOp.inputToken&&!(m.name in (listOp.fixed||{}))&&!(service?.accountMembers||[]).includes(m.name));
 const scopeDefaults=()=>Object.fromEntries(scopeMembers.map(m=>[m.name,m.enum?m.enum[0]:['integer','long'].includes(m.type)?String(Math.min(m.max??100,100)):'']));
 const namedCurrent=()=>!namedAuthority||currentNamedAuthority.current===namedAuthority;
 const fresh=()=>{setPipelineRead(null);return ++revision.current};
 const valid=epoch=>alive.current&&namedCurrent()&&epoch===revision.current;
 // Browser history can unmount this view even while in-app navigation is
 // locked. Only the owning write may release its parent saving latch.
 function beginCatalogWrite(){
  const owner=()=>settle();writer.current=owner;settle();return owner;
 }
 function endCatalogWrite(owner=writer.current){
  if(owner&&writer.current===owner){writer.current=null;owner()}
 }
 useLayoutEffect(()=>{
  currentNamedAuthority.current=namedAuthority;
  return ()=>{currentNamedAuthority.current=null};
 },[namedAuthority]);
 useLayoutEffect(()=>{
  pipelineScopeRef.current=pipelineScope;
  if(pipelineList.current?.scope!==pipelineScope)pipelineList.current=null;
  setPipelineRead(current=>current?.scope===pipelineScope?current:null);
  return ()=>{pipelineScopeRef.current=null};
 },[pipelineScope]);
 useEffect(()=>()=>{alive.current=false;revision.current++;const open=writes.current>0;endCatalogWrite();if(open)settle()},[]);
 useEffect(()=>{
  let live=true;
  const path=namedAuthority?.capabilities.services.catalog.descriptors??catalog?.descriptors;
  if(!path){setDiscovery({authority:namedAuthority,services:[],admitted:false});return}
  request(path).then(async r=>{if(!r.ok)throw Error(t('Catalog descriptors are unavailable','カタログ記述子を取得できません')+' ('+r.status+').');return r.json()})
   .then(d=>{if(live&&namedCurrent()){
    const list=Array.isArray(d?.services)?d.services:[];
    const selection=namedAuthority?timestreamCatalogInitialSelection({...namedAuthority,descriptors:list,
      model:initialTimestreamModel,resource:initialTimestreamTable}):null;
    setDiscovery({authority:namedAuthority,services:list,admitted:!!selection});
    if(!namedAuthority)setModel(m=>m||list[0]?.model||'');
   }})
   .catch(e=>{if(live&&namedCurrent())setDiscovery({authority:namedAuthority,services:[],error:e.message,admitted:false})});
  return ()=>{live=false};
 },[catalog?.descriptors,namedAuthority,initialTimestreamModel,initialTimestreamTable]);
 // Fixed members are the selection the bounded model serves, and required
 // account members name the simulator account; every request of the
 // operation sends them, as SDK clients must. The parents of a data API are
 // listed by the service that owns them (target).
 async function call(op,input,target=service){
  if(!namedReady||!namedCurrent())throw Error(t('The regional Timestream view is unavailable.','リージョンの Timestream ビューは利用できません。'));
  const account=Object.fromEntries((op.members||[]).filter(m=>m.required&&(target.accountMembers||[]).includes(m.name)).map(m=>[m.name,target.account]));
  const {path,options}=buildCatalogRequest(target,op,{...account,...(op.fixed||{}),...input},region);
  const response=await request(path,options);const text=await response.text();
  if(target.protocol==='query')return decodeQuery(target,op,text);
  return text?JSON.parse(text):{};
 }
 // List rows carry the list's own serialized identity keys, which may differ
 // from the read shape's (nameWire/idWire/arnWire).
 const rowKeys=(res)=>{const l=res?.operations.list;
  if(l?.valueItems){const arn=l.valueMember===res.arnWire;return {name:arn?'':l.valueMember,id:'',arn:arn?l.valueMember:''}}
  return {name:l?.itemName||res?.nameWire,id:l?.itemId||res?.idWire,arn:l?.itemArn||res?.arnWire}};
 const keys=rowKeys(resource);
 const identity=item=>item?.[keys.name]||item?.[keys.id]||item?.[keys.arn]||'';
 const lookupValue=(item,op)=>{
  // Prefer the identity the lookup member names, then any candidate that
  // matches the member's official pattern (an ID, not a display name).
  const order=op.lookupKey==='arn'?['arn','id','name']:op.lookupKey==='id'?['id','name','arn']:['name','id','arn'];
  const values=[...order.map(k=>item[keys[k]]),item[op.lookup]].filter(v=>v!==undefined&&v!==null&&v!=='');
  const member=(op.members||[]).find(m=>m.name===op.lookup);
  if(member?.pattern){try{const re=new RegExp('^(?:'+member.pattern+')$');const hit=values.find(v=>re.test(String(v)));if(hit!==undefined)return hit}catch{/* An RE2-only pattern falls back to the identity order. */}}
  return values[0]??identity(item);
 };
 const parentInput=(op,item)=>!parentResource?rowParents(op,item,scope):op?.parent&&parent?{...ancestorInput(ancestry,op,grandparent),[op.parent]:parent}:{};
 // Some official lists return plain ARNs or names; each becomes an item
 // carrying that one identifying key. An item that is a union holds its
 // resource in one member.
 const listRows=(list,page)=>list.items?(page[list.items]||[]).map(row=>list.itemMember?row[list.itemMember]:row):list.valueItems?(page[list.valueItems]||[]).map(value=>({[list.valueMember]:value})):[];
 const continuation=(list,page)=>(list.moreResults&&page[list.moreResults]?page[list.valueItems]?.at(-1):page[list.outputToken])||'';
 // The input of one list page, or null while a required member has no value.
 function listInput(list,token,owner=parent,values=scope,ancestor=grandparent){
  const selection={};
  for(const member of scopeMembers){const value=values[member.name];if(value===undefined||value==='')return null;selection[member.name]=['integer','long'].includes(member.type)?Number(value):value}
  return {...acmListInput(service,list),...(list.parent&&owner?{...ancestorInput(ancestry,list,ancestor),[list.parent]:owner}:{}),...selection,...(token&&list.inputToken?{[list.inputToken]:token}:{})};
 }
 // The current row of a resource that no operation reads alone: first on the
 // page it was opened from, then on every page.
 async function listedRow(item,epoch){
  const list=resource.operations.list,update=resource.operations.update,arn=item[keys.arn];
  // The edit may have changed the name that the update looks up; an ARN stays.
  const same=row=>arn?row[keys.arn]===arn:lookupValue(row,update)===lookupValue(item,update);
  let token=pager.tokens[pager.index]||'',first=!token;
  for(let pages=0;pages<100;pages++){
   const input=listInput(list,token);if(!input)break;
   const page=await call(list,input);if(!valid(epoch))return null;
   const row=listRows(list,page).find(same);if(row)return row;
   token=continuation(list,page);
   if(!token){if(first)break;first=true}
  }
  throw Error(t('The current values could not be read. Open the resource from the list again.','現在の値を読み取れませんでした。一覧から開き直してください。'));
 }
 // A parent row may carry only an ARN (Cloud Directory schema ARNs).
 const rowId=(res,r)=>{const k=rowKeys(res);return r?.[k.id]||r?.[k.name]||r?.[k.arn]||''};
 // ListRecommendations identifies a review by ARN even when its summary includes a name.
 const parentValue=row=>listOp?.parent==='CodeReviewArn'?(row?.CodeReviewArn||''):rowId(parentResource,row);
 async function loadParents(epoch,preferred,above){
  const list=parentResource?.operations.list;if(!list)return {owner:''};
  let ancestor='',moved=false;
  if(ancestry){
   const top=ancestry.resource.operations.list,page=await call(top,{},ancestry.service);if(!valid(epoch))return {owner:''};
   const rows=listRows(top,page);setGrandparents(rows);
   ancestor=rows.some(r=>rowId(ancestry.resource,r)===above)?above:rowId(ancestry.resource,rows[0]);setGrandparent(ancestor);
   // A selection that disappeared was replaced. Say so before the next read.
   moved=ancestor!==above;if(moved)forgetList();
   if(!ancestor){setParents([]);setParent('');return {owner:''}}
  }
  const page=await call(list,ancestry?{[ancestry.member]:ancestor}:{},parentOwner.service);if(!valid(epoch))return {owner:''};
  const rows=[...unlistedParents(parentOwner.service,parentResource),...listRows(list,page)];setParents(rows);
  const keep=rows.some(r=>parentValue(r)===preferred)?preferred:parentValue(rows[0]);
  setParent(keep);if(keep!==preferred){moved=true;forgetList()}
  return {owner:keep,ancestor,moved};
 }
 // No row, count or next page is known until a list answers.
 const noRows=()=>{setItems([]);setNext('');setCounted(false)};
 // The rows and the page tokens belong to one selection.
 const forgetList=()=>{noRows();setPager({tokens:[''],index:0})};
 // Every change of the selection starts here. A running read of the earlier
 // selection must not continue, even when no list follows.
 const newSelection=()=>{fresh();setLoading(false);setLoadError('');forgetList()};
 // A selection passes its parent explicitly: the state update is not yet
 // visible to this render's closure. The first page resets the token trail.
 async function load(token='',preferred=parent,values=scope,above=grandparent){
  if(!namedReady||!namedCurrent()||!service||!resource||['service-quotas','cloudcontrol','organizations'].includes(service.model))return;const epoch=fresh();setLoading(true);setLoadError('');setPage('list');setDetail(null);setTags(null);setEditing(null);setSelected(null);setChosen([]);setFieldErrors({});
  pipelineList.current=null;
  if(!token)setPager({tokens:[''],index:0});
  try{
   let owner=preferred,ancestor=above,moved=false;if(parentResource){({owner,ancestor,moved}=await loadParents(epoch,preferred,above));if(!valid(epoch))return;if(!owner){noRows();return}}
   // A token of the earlier parent does not page the new one.
   if(moved)token='';
   const list=resource.operations.list,input=list&&listInput(list,token,owner,values,ancestor);
   if(!input){noRows();return}
   const page=await call(list,input);
   if(valid(epoch)){
    const rows=listRows(list,page);
    if(pipelineScope&&pipelineScopeRef.current===pipelineScope&&Array.isArray(rows)){
     // Remember membership, not copies or additional strong references to
     // the native list. The catalog's existing items state owns the rows.
     pipelineList.current={scope:pipelineScope,rows:new WeakSet(rows.filter(row=>row&&typeof row==='object'))};
    }
    setItems(rows);
    setNext(continuation(list,page));setCounted(true);
   }
  }catch(e){if(valid(epoch)){noRows();setLoadError(e.message)}}finally{if(valid(epoch))setLoading(false)}
 }
 useEffect(()=>{const values=scopeDefaults();setScope(values);setFilter('');setError('');setNotice('');setDeregisterTarget(null);
  newSelection();
  if(delegatedWhole||!namedReady||(legacyAIOpsSelected&&!legacyAIOpsReady))return;
  load('',parent,values)},[model,kind,region,namedReady,legacyAIOpsReady]);
 // Service tokens page forward; earlier pages are reached by their tokens.
 function turnPage(index){
  if(index===pager.index+1&&next){setPager(p=>({tokens:[...p.tokens.slice(0,p.index+1),next],index:p.index+1}));load(next);return}
  if(index>=0&&index<pager.tokens.length){const token=pager.tokens[index];if(token){setPager(p=>({...p,index}));load(token)}else load('')}
 }
 async function readBatchRevision(item){
  const arn=batchARN(item),op=batchOperations.describe;
  if(!arn||!op)throw Error(t('An exact job definition revision is required. Reload the list.','ジョブ定義の正確なリビジョンが必要です。一覧を更新してください。'));
  const out=await call(op,{[op.names]:[arn]});
  const value=(out[op.items]||[]).find(row=>batchARN(row)===arn);
  if(!value)throw Error(t('This job definition revision is no longer listed.','このジョブ定義リビジョンは一覧にありません。'));
  return value;
 }
 // CUR describes at most five definitions per page and has no Get operation.
 async function readCURDefinition(item,epoch){
  const op=resource.operations.list;
  let token;
  for(let pageNumber=0;pageNumber<5;pageNumber++){
   const input={MaxResults:5};
   if(token)input[op.inputToken]=token;
   const page=await call(op,input);
   if(!valid(epoch))return null;
   const current=listRows(op,page).find(row=>row.ReportName===item.ReportName);
   if(current)return current;
   token=page[op.outputToken];
   if(!token)break;
  }
  throw Error(t('This report definition is no longer listed.','このレポート定義は一覧にありません。'));
 }
 async function inspect(item,written=false){
  const listing=pipelineList.current;
  const pipelineSelection=pipelineScope&&listing?.scope===pipelineScope&&listing.rows.has(item)?codePipelineIdentity(item):null;
  const read=resource.operations.read;const epoch=fresh();setError('');setPage('detail');setTags(null);setEditing(null);setSelected(item);setFieldErrors({});
  // Without a read operation, a list that describes named resources gives
  // the details; otherwise the listed projection is the detail view.
  try{
   setLoading(true);setDetail(null);
   let value=item,token;
   if(batchDefinition){value=await readBatchRevision(item);if(!valid(epoch))return null}
   else if(curEdit){value=await readCURDefinition(item,epoch);if(!valid(epoch))return null}
   else if(read){const out=await call(read,{...parentInput(read,item),[read.lookup]:lookupValue(item,read)});if(!valid(epoch))return null;({value,token}=catalogReadSnapshot(read,resource,out))}
   else{
    const describe=resource.operations.describe,list=resource.operations.list;
    // A describe operation whose names member is one string (RDS
    // DescribeDBSubnetGroups DBSubnetGroupName) reads one resource by name.
    if(appBlock){
     const input=appStreamAppBlockDetailInput(resource,item);
     if(!input)throw Error(t('App block ARN is unavailable. Reload the list.','App Block ARN がありません。一覧を更新してください。'));
     const out=await call(list,input);if(!valid(epoch))return null;
     value=(out[list.items]||[]).find(row=>row.Arn===item.Arn);
     if(!value)throw Error(t('App block is no longer listed.','App Block が一覧にありません。'));
    }
    else if(describe&&(describe.members||[]).some(m=>m.name===describe.names&&m.type==='string')){const page=await call(describe,{...parentInput(describe,item),[describe.names]:identity(item)});if(!valid(epoch))return null;value=(page[describe.items]||[])[0]||item}
    else if(describe&&list?.valueItems){const page=await call(describe,{...parentInput(describe,item),[describe.names]:[item[list.valueMember]]});if(!valid(epoch))return null;value=(page[describe.items]||[])[0]||item}
    // The row was read before the write.
    else if(written&&list&&resource.operations.update){value=await listedRow(item,epoch);if(!valid(epoch))return null;setSelected(value)}
   }
   setDetail(value);
   // Keep the shared raw diagnostics unchanged, without prolonging their
   // lifetime in this feature. Store only scoped identity and allowed cells.
   if(pipelineSelection&&pipelineScopeRef.current===pipelineScope){
    setPipelineRead({scope:pipelineScope,epoch,...pipelineSelection,stages:codePipelineStages(value,pipelineSelection)});
   }
   await loadTags(epoch,value);return valid(epoch)?{value,token}:null;
  }catch(e){if(valid(epoch))setError(e.message);return null}finally{if(valid(epoch))setLoading(false)}
 }
 async function loadTags(epoch,value){
  // Local foundation model mappings are read-only and have no tag API.
  if(service.model==='bedrock'&&resource.kind==='foundationModel')return;
  const listTags=service.tagging?.['list-tags'];
  // Without a list-tags operation the description itself carries the tags.
  if(!listTags&&resource.tagsWire){if(valid(epoch))setTags(value?.[resource.tagsWire]||[]);return}
  const target=listTags&&tagTarget(service,resource,value,region,listTags);
  if(target){try{const tagged=await call(listTags,{[listTags.lookup]:target});if(valid(epoch))setTags(tagged[listTags.tagsKey]||null)}catch{/* Tag permission is independent of read permission. */}}
 }
 // Fixed and account members are filled by call(), so the form omits them. It
 // asks for a parent that the panel does not offer.
 const skipped=op=>new Set([parentResource&&op?.parent,ancestry?.member,'ClientToken','clientToken','ClientRequestToken','clientRequestToken',...Object.keys(op?.fixed||{}),...(service?.accountMembers||[])].filter(Boolean));
 // Field values are converted and validated before any request; with a
 // problem nothing is sent.
 const readFields=(members,values,edit)=>formInput(service,members,values,{...edit,t});
 const createOp=batchDefinition?batchOperations.create:resource?.operations.create;
 const fields=useMemo(()=>fieldOrder(formMembers(createOp,skipped(createOp)),resource),[createOp]);
 // Without a parent to choose, the scope of the list is the likely place.
 const placed=()=>parentResource||!createOp?.parent?{}:Object.fromEntries(scopeMembers.filter(m=>scope[m.name]&&fields.some(f=>f.name===m.name)).map(m=>[m.name,scope[m.name]]));
 function openCreate(){setForm(placed());setFieldErrors({});setError('');setNotice('');setPage('create')}
 async function create(nativeInput){
  if(batchDefinition&&(busy||writer.current))return;
  const op=createOp;const {input,problems}=nativeInput?{input:nativeInput,problems:{}}:readFields(fields,form);
  setFieldErrors(problems);if(Object.keys(problems).length){setError('');return}
  const epoch=fresh(),owner=batchDefinition?beginCatalogWrite():null;
  setBusy(true);if(!owner)onSaving(true);setError('');setNotice('');
  let created=false;
  try{await call(op,{...parentInput(op),...input});created=true}
  catch(e){if(owner?valid(epoch):alive.current)setError(e.message)}
  finally{if(owner)endCatalogWrite(owner);if(alive.current){setBusy(false);if(!owner)settle()}}
  // Reload only after an acknowledged write so a failure stays visible.
  if(created&&(owner?valid(epoch):alive.current)){
   const reloadEpoch=revision.current+1;await load();
   if(owner?valid(reloadEpoch):alive.current){setNotice(t('Resource created.','リソースを作成しました。'));setForm({})}
  }
 }
 async function deregisterBatchRevision(item){
  const op=batchOperations.deregister,arn=deregisterARN(item);
  if(!arn||busy||writer.current)return;
  const epoch=fresh(),owner=beginCatalogWrite();
  setDeregisterTarget(null);setBusy(true);setError('');setNotice('');
  let acknowledged=false;
  try{
   await call(op,{[op.lookup]:arn});if(!valid(epoch))return;
   acknowledged=true;setPage('detail');setSelected(item);setChosen([]);setDetail(null);setTags(null);setLoading(true);
   const value=await readBatchRevision(item);if(!valid(epoch))return;
   if(value.status!=='INACTIVE')throw Error('The revision is not inactive.');
   setSelected(value);setDetail(value);
   setItems(items=>items.map(row=>batchARN(row)===arn?value:row));
   setNotice(t('Revision deregistered. It remains visible as INACTIVE.','リビジョンの登録を解除しました。INACTIVE として引き続き表示されます。'));
   await loadTags(epoch,value);
  }catch(e){if(valid(epoch))setError(acknowledged?
   t('Deregistration was accepted, but the revision status could not be confirmed. Refresh the revision.','登録解除は受理されましたが、状態を確認できませんでした。リビジョンを更新してください。'):e.message)}
  finally{endCatalogWrite(owner);if(valid(epoch))setLoading(false);if(alive.current)setBusy(false)}
 }
 const offered=item=>offeredMembers(resource?.operations.delete,item);
 function askRemove(item){setForm({});setFieldErrors({});setConfirm(item)}
 async function remove(item){
  const {input,problems}=readFields(offered(item),form);
  setFieldErrors(problems);if(Object.keys(problems).length)return;
  const op=resource.operations.delete;setConfirm(null);fresh();setBusy(true);onSaving(true);setError('');setNotice('');
  let removed=false;
  // An operation that deletes several resources takes a list, and reports in
  // its answer the ones it did not delete.
  const listed=op.members?.find(m=>m.name===op.lookup)?.type==='list',target=lookupValue(item,op);
  try{const kept=(await call(op,{...parentInput(op,item),...input,[op.lookup]:listed?[target]:target}))?.Unsuccessful?.[0];if(kept)throw Error(kept.Error?.Code+': '+kept.Error?.Message);removed=true}
  catch(e){if(alive.current)setError(e.message)}finally{if(alive.current){setBusy(false);settle()}}
  if(removed&&alive.current){await load();if(alive.current)setNotice(t('Resource deleted.','リソースを削除しました。'))}
 }
 // One native write per action; the detail is read again from the service
 // only after the write is acknowledged, and a failure stays visible.
 async function writeDetail(op,input,done){
  if(curEdit&&(busy||writer.current))return false;
  const epoch=fresh(),owner=curEdit?beginCatalogWrite():null;
  const active=()=>owner?valid(epoch):alive.current;
  setBusy(true);if(!owner)onSaving(true);setError('');setNotice('');
  let written=false;
  try{await call(op,input);written=true}
  catch(e){if(active())setError(e.message)}
  finally{if(owner)endCatalogWrite(owner);if(alive.current){setBusy(false);if(!owner)settle()}}
  if(!written||!active())return false;
  const current=await inspect(selected,true);
  if(alive.current&&(!owner||current))setNotice(done);
  return written;
 }
 const updateOp=resource?.operations.update;
 const curEdit=service?.model==='cur' && updateOp?.name==='ModifyReportDefinition';
 const updateFields=updateOp?fieldOrder(formMembers(updateOp,new Set([...skipped(updateOp),updateOp.parent,updateOp.lookup,updateOp.token,...(updateOp.lookupAlt||[])])).filter(m=>!updateOp.editable||updateOp.editable.includes(m.name)||curEdit&&m.name==='ReportDefinition'),resource):[];
 const retentionEdit=isKinesisVideoRetention(service,resource,updateOp);
 const canEdit=!batchDefinition&&updateOp&&(retentionEdit||updateFields.length>0);
 const missingEditToken=()=>t('The service did not return the current version. Reopen Edit to read the resource again.','現在のバージョンを取得できませんでした。編集を開き直してください。');
 function startEdit(value=detail,token){
  if(catalogUpdateInput(updateOp,{},{},token)===null){setError(missingEditToken());return}
  if(retentionEdit){
   const retention=kinesisRetentionEdit(value,token);
   if(!retention){setError(t('Current stream name, version, or retention could not be read.','現在のストリーム名、バージョン、または保持期間を取得できませんでした。'));return}
   setNotice('');setError('');setFieldErrors({});setEditing({retention});setPage('edit');return;
  }
  const current={...value};
  if(curEdit){
   const definition={...value};delete definition.ReportStatus;
   current.ReportDefinition=definition;
  }
  const values=editValues(service,updateOp,updateFields,current);
  setNotice('');setError('');setFieldErrors({});setEditing({values,initial:values,token});setPage('edit');
 }
 // Editing from the list reads the resource first, so the form starts from
 // its current description.
 async function editFromList(item){const snapshot=await inspect(item);if(snapshot?.value&&alive.current)startEdit(snapshot.value,snapshot.token)}
 async function saveUpdate(){
  const op=updateOp;
  if(retentionEdit){
   const next=kinesisRetentionUpdate(editing.retention);
   if(next.problem==='hours'){setError('');setFieldErrors({retention:t('Enter a whole number from 1 to 87,600.','1 ～ 87,600 の整数を入力してください。')});return}
   if(next.problem==='snapshot'){setError(missingEditToken());return}
   if(next.problem==='unchanged'){setError(t('Choose a different data retention period.','別のデータ保持期間を指定してください。'));return}
   const ok=await writeDetail(op,next.input,t('Data retention period updated.','データ保持期間を更新しました。'));
   if(ok&&alive.current)setEditing(null);
   return;
  }
  const {input,problems,changed}=readFields(updateFields,editing.values,{initial:editing.initial,replaces:op.replaces,clears:op.clears});
  setFieldErrors(problems);
  if(Object.keys(problems).length){setError('');return}
  if(!changed&&!curEdit){setError(t('Change at least one field.','少なくとも 1 つの項目を変更してください。'));return}
  const update=catalogUpdateInput(op,{...parentInput(op,selected),[op.lookup]:lookupValue(selected,op)},input,editing.token);
  if(update===null){setError(missingEditToken());return}
  const ok=await writeDetail(op,update,t('Resource updated.','リソースを更新しました。'));
  if(ok&&alive.current)setEditing(null);
 }
 const detailTarget=op=>tagTarget(service,resource,detail,region,op);
 const tagOp=service?.tagging?.tag,untagOp=service?.tagging?.untag;
 const tagsMember=tagOp?.members?.find(m=>m.shape&&tagShape(service.inputShapes,m.shape));
 const keysMember=untagOp?.members?.find(m=>m.name!==untagOp.lookup&&m.type==='list'&&m.element==='string');
 async function addTag(){
  const key=tagForm.key.trim();
  if(!key){setFieldErrors({tagKey:t('Enter a tag key.','タグキーを入力してください。')});return}
  setFieldErrors({});
  const ok=await writeDetail(tagOp,{[tagOp.lookup]:detailTarget(tagOp),[tagsMember.name]:tagValue(tagShape(service.inputShapes,tagsMember.shape),[[key,tagForm.value]])},t('Tag added.','タグを追加しました。'));
  if(ok&&alive.current)setTagForm({key:'',value:''});
 }
 async function removeTag(key){
  await writeDetail(untagOp,{[untagOp.lookup]:detailTarget(untagOp),[keysMember.name]:[key]},t('Tag removed.','タグを削除しました。'));
 }
 // One form control per member: a derived label, the official member name,
 // a required or optional mark, and the problem found at that field. Values
 // stay the text the control edits until the form is submitted.
 function field(member,values,update){
  // Editing a field clears the problem reported at it.
  const set=value=>{update(current=>({...current,[member.name]:value}));setFieldErrors(errors=>{if(!(member.name in errors))return errors;const rest={...errors};delete rest[member.name];return rest})};
  const kind=control(service,member);
  const hint=kind==='tags'?t('One key=value per line.','1 行に 1 つの key=value を入力します。'):kind==='json'?t('JSON value with official member names, for example ','公式メンバー名による JSON 値。例: ')+JSON.stringify(example(service.inputShapes,member.shape)):member.type==='list'?t('Comma-separated values.','カンマ区切りの値。'):'';
  const props={key:member.name,controlId:'catalog-field-'+member.name,label:<>{humanize(member.name)}{member.required?'':<i>{' - '+t('optional','任意')}</i>}</>,
   description:<><span className="catalog-key">{member.name}</span>{hint?' · '+hint:''}</>,errorText:fieldErrors[member.name]};
  if(kind==='toggle')return <FormField {...props}><Toggle checked={values[member.name]===true} onChange={e=>set(e.detail.checked)}>{humanize(member.name)}</Toggle></FormField>;
  if(kind==='enum')return <FormField {...props}><Select selectedOption={values[member.name]?{value:values[member.name],label:values[member.name]}:null} placeholder={t('Choose','選択')} onChange={e=>set(e.detail.selectedOption.value)} options={member.enum.map(v=>({value:v,label:v}))}/></FormField>;
  if(kind==='tags')return <FormField {...props}><Textarea rows={3} value={values[member.name]??''} onChange={e=>set(e.detail.value)} placeholder="team=web"/></FormField>;
  if(kind==='lines')return <FormField {...props} stretch><Textarea rows={6} value={values[member.name]??''} onChange={e=>set(e.detail.value)} spellcheck={false}/></FormField>;
  if(kind==='json')return <FormField {...props} stretch><Textarea rows={4} value={values[member.name]??''} onChange={e=>set(e.detail.value)} spellcheck={false}/></FormField>;
  return <FormField {...props}><Input value={values[member.name]??''} onChange={e=>set(e.detail.value)} inputMode={['integer','long','float','double'].includes(member.type)?'numeric':undefined}/></FormField>;
 }
 const kindName=res=>humanize(res?.kind||'');
 const columnKeys=useMemo(()=>pickColumns(items,[keys.name,keys.id,keys.arn].filter(Boolean)),[items,keys.name,keys.id,keys.arn]);
 const shown=useMemo(()=>items.filter(row=>matches(row,filter)),[items,filter]);
 if(descriptorError)return <Alert type="error">{descriptorError}</Alert>;
 if(services===null)return <Box>{t('Loading','読み込み中')}</Box>;
 if(legacyAIOpsSelected&&!legacyAIOpsReady)return <Alert type="info">{t('The legacy AI Operations catalog view is unavailable.','従来の AI オペレーションのカタログビューは利用できません。')}</Alert>;
 if(!namedReady||namedTable&&!resource)return <Alert type="info">{t('The regional Timestream view is unavailable.','リージョンの Timestream ビューは利用できません。')}</Alert>;
 if(!services.length)return <Alert type="info">{t('No catalog services are enabled.','有効なカタログサービスはありません。')}</Alert>;
 const namedCatalogNav=()=> {
  const blockWriting=e=>{if(busy||writer.current!==null)e.preventDefault()};
  const databases=timestreamCatalogLandingHref(capabilities,region);
  const tables=timestreamCatalogTableHref({capabilities,descriptors:services,region});
  return <SpaceBetween size="xs" direction="horizontal">
    <Button href={'#/catalog?'+new URLSearchParams({region})} disabled={busy} onClick={blockWriting}>{t('All catalog services','すべてのカタログサービス')}</Button>
    {databases&&<Button href={databases} disabled={busy||model==='timestream-write'&&kind!=='table'} onClick={blockWriting}>{t('Databases','データベース')}</Button>}
    {tables&&model==='timestream-write'&&<Button href={tables} disabled={busy||kind==='table'} onClick={blockWriting}>{t('Tables','テーブル')}</Button>}
  </SpaceBetween>;
 };
 const catalogHeader=<Header variant="h1" description={delegatedWhole?undefined:t('Bounded configuration metadata through each service\'s native API. Unlisted official operations return HTTP 501.','各サービスのネイティブ API で扱う、範囲を限定した設定メタデータです。一覧にない公式操作は HTTP 501 を返します。')}
   actions={<Link external href="/_simulator/docs/catalog.html">{t('API reference','API リファレンス')}</Link>}>{named&&model===initialTimestreamModel?service.title:t('AWS service catalog','AWS サービスカタログ')}</Header>;
 const picker=named?namedCatalogNav():<FormField label={t('Catalog service','カタログサービス')}><Select selectedOption={{value:model,label:service?.title}} filteringType="auto" disabled={busy} onChange={e=>{if(writer.current)return;setModel(e.detail.selectedOption.value);setKind('');setParent('');setParents([])}} options={services.map(s=>({value:s.model,label:s.title,description:s.operations.length+' / '+s.officialOperations+' '+t('official operations','公式操作')}))}/></FormField>;
 // The projects are in the AWS Emulator, but the simulator runs their builds.
 const resources=delegated&&<SpaceBetween size="l">
   {delegated.partial&&codeBuildPanel(service)&&<BuildActivity key={region} region={region} request={request} logsInEmulator={!!capabilities.emulatorResources.logs}/>}
   <EmulatorResources key={delegated.service} view={delegated} label={delegated.label} region={region} request={request}/>
 </SpaceBetween>;
 // Every view that offers the picker has the same frame, so that the picker
 // keeps the focus when the selection moves between them.
 const frame=(body,header)=><ContentLayout header={header} disableOverlap={!header}><SpaceBetween size="l">{picker}{body}</SpaceBetween></ContentLayout>;
 if(delegatedWhole)return frame(resources,catalogHeader);
 if(service?.model==='application-autoscaling')return frame(
  applicationScalingOperations.every(op=>service.operations.includes(op))?<ApplicationAutoScaling key={region} request={request} region={region} beginWrite={()=>{
    if(busy||writer.current)return null;
    const owner=beginCatalogWrite();setBusy(true);
    return ()=>{if(writer.current!==owner)return;endCatalogWrite(owner);if(alive.current)setBusy(false)};
  }}/>:<Alert type="info">{t('Application Auto Scaling operations are unavailable.','Application Auto Scaling の操作は利用できません。')}</Alert>);
 if(service?.model==='timestream-query'){
  const href=timestreamCatalogTableHref({capabilities,descriptors:services,region,writing:busy||writer.current!==null});
  return frame(
  href?<Button href={href} onClick={e=>{if(writer.current!==null)e.preventDefault()}}>{t('Choose a table to query','問い合わせるテーブルを選択')}</Button>:
    <Alert type="info">{t('The regional Timestream table view is unavailable.','リージョンの Timestream テーブルビューは利用できません。')}</Alert>);
 }
 if(['service-quotas','cloudcontrol','organizations'].includes(service?.model))return frame(
  service.model==='cloudcontrol' ? (cloudControlAvailable(service) ?
   <CloudControl key={region} request={request} region={region} t={t} beginWrite={()=>{
    if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
    return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)};
   }}/> : <Alert type="info">{t('Cloud Control operations are unavailable.','Cloud Control の操作は利用できません。')}</Alert>) :
   service.model==='organizations'?<Organizations key={region} request={request} region={region} onSaving={onPanelPending}/>:quotaConsoleAvailable(service)?<ServiceQuotas key={region} request={request} region={region} account={service.account} onSaving={onPanelPending}/>:<Alert type="info">{t('Service Quotas discovery and request operations are unavailable.','Service Quotas の検出とリクエスト操作は利用できません。')}</Alert>);
 const singular=kindName(resource),many=appBlock?t('App blocks','App Block'):plural(singular);
 const createLabel=appBlock?t('Create app block','App Block を作成'):t('Create ','作成: ')+phrase(singular);
 const pick=chosen[0];
 const toList=e=>{e?.preventDefault?.();if(!busy)load()};
 const crumbs=last=><BreadcrumbGroup ariaLabel={t('Catalog location','カタログ内の位置')} onFollow={e=>{e.preventDefault();if(e.detail.href==='#list')toList()}}
   items={[{text:service.title,href:'#list'},...(appBlock?[{text:t('Applications Manager','Applications Manager'),href:'#list'}]:[]),{text:many,href:'#list'},...(last?[{text:last,href:'#here'}]:[])]}/>;
 const alerts=<>{error&&<Alert type="error" header={t('Request failed','リクエストに失敗しました')}>{error}</Alert>}
  {notice&&<Alert type="success" dismissible onDismiss={()=>setNotice('')}>{notice}</Alert>}</>;
 const deregisterLabel=t('Deregister revision','リビジョンの登録を解除');
 const deregisterButton=item=>batchDefinition&&batchOperations.deregister&&batchOperations.describe&&
  <Button disabled={busy||loading||!deregisterARN(item)} onClick={()=>setDeregisterTarget(item)}>{deregisterLabel}</Button>;
 const batchModal=batchDefinition&&!!deregisterARN(deregisterTarget)&&<Modal visible onDismiss={()=>setDeregisterTarget(null)} header={deregisterLabel}
  footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
   <Button onClick={()=>setDeregisterTarget(null)}>{t('Cancel','キャンセル')}</Button>
   <Button variant="primary" disabled={busy} onClick={()=>deregisterBatchRevision(deregisterTarget)}>{deregisterLabel}</Button>
  </SpaceBetween></Box>}>
  <SpaceBetween size="s"><strong>{deregisterARN(deregisterTarget)}</strong>
   <div>{t('Only this revision becomes INACTIVE and remains in the list.','このリビジョンのみ INACTIVE になり、一覧には残ります。')}</div>
  </SpaceBetween>
 </Modal>;
 const confirmModal=!batchDefinition&&<Modal visible={!!confirm} onDismiss={()=>setConfirm(null)} header={t('Delete ','削除: ')+phrase(singular)}
   footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs"><Button onClick={()=>setConfirm(null)}>{t('Cancel','キャンセル')}</Button><Button variant="primary" onClick={()=>remove(confirm)}>{t('Delete','削除')}</Button></SpaceBetween></Box>}>
   {t('Delete','削除')} <strong>{identity(confirm||{})}</strong>{confirm?.[keys.id]&&confirm[keys.id]!==identity(confirm)?' ('+confirm[keys.id]+')':''}? {t('This sends ','次の操作を送信します: ')}<code>{resource?.operations.delete?.name}</code>.
   {offered(confirm).map(member=>field(member,form,values=>setForm(values)))}
  </Modal>;
 if(page==='create'&&createOp&&appBlock){
  return <ContentLayout header={<SpaceBetween size="s">{crumbs(createLabel)}<Header variant="h1">{createLabel}</Header></SpaceBetween>}>
    <AppStreamAppBlockForm busy={busy} error={error} onCancel={()=>{setError('');setPage('list')}} onCreate={create}/>
   </ContentLayout>;
 }
 if(page==='create'&&createOp&&batchDefinition){
  return <ContentLayout header={<SpaceBetween size="s">{crumbs(createLabel)}<Header variant="h1">{createLabel}</Header></SpaceBetween>}>
    <BatchJobDefinitionForm busy={busy} error={error} onCancel={()=>{setError('');setPage('list')}} onCreate={create} t={t}/>
   </ContentLayout>;
 }
 if(page==='create'&&createOp&&batchQueue){
  return <ContentLayout header={<SpaceBetween size="s">{crumbs(createLabel)}<Header variant="h1">{createLabel}</Header></SpaceBetween>}>
    <BatchQueueForm region={region} request={request} busy={busy} error={error} onCancel={()=>{setError('');setPage('list')}} onCreate={input=>{setCreatedQueue(input.jobQueueName);create(input)}} t={t}/>
   </ContentLayout>;
 }
 if(page==='create'&&createOp){
  return <ContentLayout header={<SpaceBetween size="s">{crumbs(t('Create','作成'))}<Header variant="h1" description={<>{t('Sends ','送信する操作: ')}<code>{createOp.name}</code>{t(' to the simulator. Unlisted official members are available through SDKs.','。一覧にない公式メンバーは SDK から利用できます。')}</>}>{createLabel}</Header></SpaceBetween>}>
   <form onSubmit={e=>{e.preventDefault();create()}}><Form errorText={error||undefined} errorIconAriaLabel={t('Error','エラー')}
     actions={<SpaceBetween direction="horizontal" size="xs"><Button formAction="none" variant="link" disabled={busy} onClick={()=>{setError('');setPage('list')}}>{t('Cancel','キャンセル')}</Button><Button variant="primary" formAction="submit" loading={busy}>{t('Create','作成')}</Button></SpaceBetween>}>
    <SpaceBetween size="l">
     {parentResource&&<Container header={<Header variant="h2">{humanize(parentResource.kind)}</Header>}><Box>{parent}</Box></Container>}
     <Container header={<Header variant="h2">{t('Settings','設定')}</Header>}>
      <SpaceBetween size="l">{fields.length?fields.map(member=>field(member,form,values=>setForm(values))):<Box>{t('This operation takes no editable members.','この操作には編集できるメンバーがありません。')}</Box>}</SpaceBetween>
     </Container>
    </SpaceBetween></Form></form>
  </ContentLayout>;
 }
 const name=identity(selected)||identity(detail);
 if(page==='edit'&&editing){
  return <ContentLayout header={<SpaceBetween size="s">{named&&namedCatalogNav()}{crumbs(name)}<Header variant="h1" description={<>{t('Changes are sent with ','変更は ')}<code>{updateOp.name}</code>{t('. Only changed and required fields are sent.',' で送信されます。変更した項目と必須項目だけを送信します。')}</>}>{t('Edit','編集')+' '+name}</Header></SpaceBetween>}>
   <form onSubmit={e=>{e.preventDefault();saveUpdate()}}><Form errorText={error||undefined} errorIconAriaLabel={t('Error','エラー')}
     actions={<SpaceBetween direction="horizontal" size="xs"><Button formAction="none" variant="link" disabled={busy} onClick={()=>{setError('');setFieldErrors({});setEditing(null);setPage('detail')}}>{t('Cancel','キャンセル')}</Button><Button variant="primary" formAction="submit" loading={busy}>{t('Save changes','変更を保存')}</Button></SpaceBetween>}>
    <Container header={<Header variant="h2">{t('Settings','設定')}</Header>}>
     {retentionEdit&&editing.retention?<KinesisVideoRetention edit={editing.retention} busy={busy} error={fieldErrors.retention} t={t}
      onChange={fields=>{setError('');setFieldErrors({});setEditing(current=>current?.retention&&{...current,retention:{...current.retention,...fields}})}}/>:
      <SpaceBetween size="l">{updateFields.map(member=>field(member,editing.values,values=>setEditing(current=>current&&{...current,values:values(current.values)})))}</SpaceBetween>}
    </Container></Form></form>
  </ContentLayout>;
 }
 if(page==='detail'||page==='edit'){
  const access=rePostTarget(service,resource,detail);
  const entries=Object.entries(detail||{}).filter(([k])=>!access?.shown.includes(k));
  const scalars=entries.filter(([,v])=>isScalar(v)||Array.isArray(v)&&v.every(x=>isScalar(x)));
  const complex=entries.filter(([k,v])=>!scalars.some(([s])=>s===k)&&k!==resource.tagsWire);
  const section=(k,v)=>{
   const columns=tableShape(v);
   if(columns)return <Table key={k} variant="container" items={v} header={<Header variant="h2" counter={'('+v.length+')'} description={official(k)}>{humanize(k)}</Header>}
     columnDefinitions={columns.map(c=>({id:c,header:humanize(c),cell:row=>row[c]===undefined||row[c]===null?'-':display(row[c])}))}/>;
   if(v&&typeof v==='object'&&!Array.isArray(v)&&Object.values(v).every(x=>isScalar(x)||Array.isArray(x)&&x.every(isScalar))&&Object.keys(v).length)
    return <Container key={k} header={<Header variant="h2" description={official(k)}>{humanize(k)}</Header>}>
     <KeyValuePairs columns={2} items={Object.entries(v).map(([n,x])=>({label:<span className="catalog-key">{humanize(n)}</span>,value:<span className="catalog-key">{display(x)}</span>}))}/></Container>;
   return <Container key={k} header={<Header variant="h2" description={official(k)}>{humanize(k)}</Header>}><pre className="catalog-json" tabIndex={0} aria-label={humanize(k)+' JSON'}>{JSON.stringify(v,null,2)}</pre></Container>;
  };
  const pairs=tagPairs(tags);
  const showPipelineStages=!loading&&page==='detail'&&pipelineScope&&pipelineRead?.scope===pipelineScope&&
    pipelineRead.epoch===revision.current&&pipelineRead.name===selected?.name&&pipelineRead.version===selected?.version;
  const ecrRepository=!loading&&page==='detail'&&service.model==='ecr'&&resource.kind==='repository'
    ?ecrTagMutabilityRepository(detail,region):null;
  const ecrEpoch=revision.current;
  const matchesECRDetail=verified=>verified?.repositoryArn===ecrRepository?.repositoryArn&&verified?.createdAt===ecrRepository?.createdAt;
  const detailRevision=revision.current;
  function projectLustre(file){
   if(!valid(detailRevision)||file.FileSystemId!==detail?.FileSystemId)return;
   const update=row=>row?.FileSystemId===file.FileSystemId?file:row;
   setDetail(update);setSelected(update);setItems(rows=>rows.map(update));
  }
  const projectVerifiedECR=verified=>{
   if(!ecrRepository||!valid(ecrEpoch)||!matchesECRDetail(verified))return;
   const update=row=>matchesECRDetail(row)?{...row,imageTagMutability:verified.mode}:row;
   setDetail(update);setSelected(update);setItems(rows=>rows.map(update));
  };
  return <ContentLayout header={<SpaceBetween size="s">{named&&namedCatalogNav()}{crumbs(name)}<Header variant="h1" description={singular}
    actions={<SpaceBetween direction="horizontal" size="xs">
     {canEdit&&<Button disabled={busy||loading||!detail} onClick={()=>updateOp.token||updateOp.replaces||updateOp.clears?editFromList(selected):startEdit()}>{t('Edit','編集')}</Button>}
     {batchDefinition&&batchOperations.describe&&<Button iconName="refresh" ariaLabel={t('Refresh revision','リビジョンを更新')} disabled={busy||loading||!batchARN(selected)} onClick={()=>inspect(selected)}/>}
     {deregisterButton(detail)}
     {!batchDefinition&&resource.operations.delete&&<Button disabled={busy||loading} onClick={()=>askRemove(selected)}>{t('Delete','削除')}</Button>}</SpaceBetween>}>{name}</Header></SpaceBetween>}>
   <SpaceBetween size="l">
    {alerts}
    <Container header={<Header variant="h2">{t('Details','詳細')}</Header>}>
     {loading?<StatusIndicator type="loading">{t('Loading','読み込み中')}</StatusIndicator>:detail?<KeyValuePairs columns={3} items={scalars.map(([k,v])=>({label:<span className="catalog-key">{humanize(k)}</span>,value:<SpaceBetween size="xxxs"><span className="catalog-key">{display(v)===''?'-':display(v)}</span><Official name={k}/></SpaceBetween>}))}/>:<Box>{t('No details','詳細はありません')}</Box>}
    </Container>
    {showPipelineStages&&<CodePipelineStages stages={pipelineRead.stages}/>}
    {!loading&&page==='detail'&&codePipelineExecutionsAvailable(service,resource,detail)&&<CodePipelineExecutions key={region+'|'+detail.name}
      request={request} region={region} name={codePipelineExecutionsAvailable(service,resource,detail)}/>}
    {ecrRepository&&<ECRTagMutability repository={ecrRepository} region={region} principal={principal}
      capabilities={capabilities} authenticationRequired={authenticationRequired}
      request={ecrNativeRequest} settingsRequest={ecrSettingsRequest} scopeKey={ecrEpoch} writeBlocked={busy}
      onVerified={projectVerifiedECR} acquireWrite={()=>{
        if(busy||writer.current||!valid(ecrEpoch))return null;
        const owner=beginCatalogWrite();setBusy(true);
        return ()=>{if(writer.current!==owner)return;endCatalogWrite(owner);if(alive.current)setBusy(false)};
      }}/>}
    {!loading&&page==='detail'&&service.model==='sesv2'&&resource.kind==='emailTemplate'&&
      <SESTemplatePreview request={rawRequest} scopeKey={revision.current} disabled={busy}
        capabilities={capabilities} authenticationRequired={authenticationRequired}
        region={region} service={service} resource={resource} selected={selected} detail={detail}/>}
    {!loading&&service.model==='servicediscovery'&&resource.kind==='service'&&detail?.Id&&
      <CloudMapInstances key={region+'-'+detail.Id} request={request} region={region} service={detail} t={t}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='firehose'&&detail?.DeliveryStreamStatus==='ACTIVE'&&
      <FirehoseRecords key={region+'-'+detail.DeliveryStreamARN} stream={detail.DeliveryStreamName} service={service} region={region} request={request} t={t} busy={busy}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&service.model==='billingconductor'&&resource.kind==='billingGroup'&&detail?.Arn&&service.queries?.GetBillingGroupCostReport&&service.queries?.ListAccountAssociations&&
      <ConductorGroupReport key={region+'-'+detail.Arn} arn={detail.Arn} queries={service.queries} call={call} t={t}/>}
    {!loading&&service.model==='cloud9'&&resource.kind==='environment'&&detail?.id&&membershipOperations.every(op=>service.operations.includes(op))&&
      <Cloud9Memberships key={region+'-'+detail.id} environmentId={detail.id} request={request} region={region} t={t} busy={busy}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&service.model==='kendra'&&resource.kind==='index'&&detail?.Id&&kendraDocumentOperations.every(op=>service.operations.includes(op))&&
      <KendraDocuments key={region+'-'+detail.Id} indexId={detail.Id} request={request} region={region} t={t} busy={busy}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&access&&<RePostAccess key={region+'|'+access.key}
      target={access} request={request} region={region} t={t} busy={busy} write={lockCustomReview}/>}
    {!loading&&page==='detail'&&latticeTarget(service,resource,detail,region)&&<LatticeAccess key={region+'|'+detail.arn}
      target={latticeTarget(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&transferServer(service,resource,detail,region)&&<TransferPrincipals key={region+'|'+detail.ServerId}
      server={transferServer(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&appFabricIngestion(service,resource,detail,region)&&<AppFabricDestinations key={region+'|'+detail.arn}
      ingestion={appFabricIngestion(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&fraudDetector(service,resource,detail,region)&&<FraudDetectorLogic key={region+'|'+detail.arn}
      detector={fraudDetector(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&fraudEventType(service,resource,detail,region)&&<FraudModels key={region+'|'+detail.arn}
      eventType={fraudEventType(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&codeArtifactRepository(service,resource,detail,region)&&<CodeArtifactPackages key={region+'|'+detail.arn}
      repository={codeArtifactRepository(service,resource,detail,region)} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&serverlessRepoApplication(service,resource,detail,region)&&<ServerlessRepoVersions key={region+'|'+detail.applicationId}
      application={serverlessRepoApplication(service,resource,detail,region)} operations={service.operations} region={region} request={request} t={t}/>}
    {!loading&&page==='detail'&&resilienceHubApp(service,resource,detail,region)&&<ResilienceHubVersions key={region+'|'+detail.appArn}
      app={resilienceHubApp(service,resource,detail,region)} region={region} request={request} t={t} busy={busy}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&grafanaWorkspace(service,resource,detail)&&<GrafanaWorkspace key={region+'|'+detail.id}
      id={detail.id} region={region} request={request} t={t} busy={busy} write={lockCustomReview}/>}
    {!loading&&page==='detail'&&mwaaEnvironment(service,resource,detail,region)&&<MwaaCapacity key={region+'|'+detail.Arn}
      environment={mwaaEnvironment(service,resource,detail,region)} current={detail} region={region} request={request} t={t} busy={busy}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}
      onEnvironment={latest=>setDetail(current=>current?.Arn===latest.Arn?latest:current)}/>}
    {!loading&&page==='detail'&&mwaaEnvironment(service,resource,detail,region)&&service.operations.includes('InvokeRestApi')&&<MwaaDags key={region+'|dags|'+detail.Arn}
      environment={mwaaEnvironment(service,resource,detail,region)} region={region} request={request} t={t} busy={busy} write={lockCustomReview}/>}
    {!loading&&service.model==='security-ir'&&resource.kind==='case'&&detail?.caseArn&&caseOperations.every(op=>service.operations.includes(op))&&
      <SecurityIRCaseActions key={region+'-'+detail.caseArn} current={detail} request={request} region={region} t={t} busy={busy}
        onCase={latest=>{setDetail(latest);setItems(rows=>rows.map(row=>row.caseArn===latest.caseArn?{...row,...latest}:row))}}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&signerProfile(service,resource,detail,region)&&<SignerJobs key={region+'|'+detail.arn+'|'+detail.profileVersion}
      profile={signerProfile(service,resource,detail,region)} region={region} request={request} busy={busy} t={t}
      onProfile={latest=>setDetail(current=>current?.arn===latest.arn?{...current,status:latest.status}:current)}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&appSyncAPI(service,resource,detail,region)&&<AppSyncResolvers key={region+'|'+detail.arn}
      id={detail.apiId} arn={detail.arn} region={region} request={request} busy={busy} t={t}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&glacierVault(service,resource,detail,region)&&<GlacierJobs key={region+'|'+detail.VaultARN+'|'+detail.CreationDate}
      name={detail.VaultName} arn={detail.VaultARN} region={region} request={request} busy={busy} t={t}
      onVault={latest=>setDetail(current=>current?.VaultARN===latest.VaultARN?latest:current)}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='acm-pca'&&resource.kind==='certificateAuthority'&&detail?.Arn&&privateCAOperations.every(op=>service.operations.includes(op))&&
      <PrivateCAAuthority key={region+'-'+detail.Arn} request={request} service={service} region={region} detail={detail} t={t}/>}
    {!loading&&page==='detail'&&service.model==='acm'&&resource.kind==='certificate'&&detail?.CertificateArn&&acmCertificateOperations.every(op=>service.operations.includes(op))&&
      <AcmCertificate key={region+'-'+detail.CertificateArn} request={request} service={service} region={region} detail={detail} t={t}
        onCertificate={latest=>setDetail(current=>current?.CertificateArn===latest.CertificateArn?latest:current)}/>}
    {!loading&&page==='detail'&&service.model==='fsx'&&resource.kind==='fileSystem'&&lustreSettings(detail)&&
      ['DescribeFileSystems','UpdateFileSystem'].every(op=>service.operations.includes(op))&&
      <LustreSettings key={region+'|'+principal+'|'+detail.FileSystemId} request={request} region={region} file={detail} t={t}
        busy={busy} write={lockCustomReview} onVerified={projectLustre}/>}
    {!loading&&page==='detail'&&service.model==='pcs'&&resource.kind==='cluster'&&detail?.id&&pcsPanelOperations.every(op=>service.operations.includes(op))&&
      <PCSCluster key={region+'|'+detail.id} identifier={detail.id} request={request} region={region} busy={busy}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='appflow'&&resource.kind==='flow'&&detail?.flowName&&
      <AppFlowRuns key={region+'-'+detail.flowName} request={request} region={region} detail={detail} t={t} busy={busy}/>}
    {!loading&&page==='detail'&&service.model==='iotfleetwise'&&resource.kind==='campaign'&&campaignNamed(detail)&&fleetWiseCampaignOperations.every(op=>service.operations.includes(op))&&
      <FleetWiseCampaign key={region+'|'+detail.name} name={detail.name} request={request} region={region} busy={busy}
        onCampaign={latest=>setDetail(current=>current?.name===latest.name?latest:current)}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='dsql'&&resource.kind==='cluster'&&detail?.identifier&&dsqlPanelOperations.every(op=>service.operations.includes(op))&&
      <DSQLCluster key={region+'|'+detail.identifier} identifier={detail.identifier} request={request} region={region} busy={busy}
        onCluster={latest=>setDetail(current=>current?.identifier===latest.identifier?latest:current)}
        write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
          return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='deadline'&&resource.kind==='queue'&&detail?.farmId&&detail?.queueId&&deadlineJobOperations.every(op=>service.operations.includes(op))&&
      <DeadlineJobs key={region+'|'+detail.farmId+'|'+detail.queueId} request={request} region={region} farm={detail.farmId} queue={detail.queueId} onPending={setBusy}/>}
    {!loading&&service.model==='wellarchitected'&&resource.kind==='workload'&&detail?.WorkloadId&&service.operations.includes('GetAnswer')&&<WorkloadReview key={region+'-'+detail.WorkloadId} request={request} region={region} id={detail.WorkloadId} lock={lockCustomReview} onWorkload={latest=>setDetail(current=>current?.WorkloadId===latest.WorkloadId?latest:current)}/>}
    {!loading&&page==='detail'&&service.model==='ram'&&resource.kind==='resourceShare'&&detail?.resourceShareArn&&<RamSharing key={region+'-'+detail.resourceShareArn} request={request} region={region} arn={detail.resourceShareArn}/>}
    {!loading&&page==='detail'&&service.model==='verifiedpermissions'&&resource.kind==='policyStore'&&detail?.policyStoreId&&service.operations.includes('IsAuthorized')&&
      <VerifiedPermissionsCheck key={region+'-'+detail.policyStoreId} policyStoreId={detail.policyStoreId} region={region} request={request} t={t}/>}
    {!loading&&service.model==='codecommit'&&resource.kind==='repository'&&detail?.repositoryId&&detail.repositoryName&&
      contentOperations.every(operation=>service.operations.includes(operation))&&<CodeCommitContent key={region+'-'+detail.repositoryId}
        request={request} region={region} repository={detail} onSaving={onPanelPending}/>}
    {!loading&&page==='detail'&&service.model==='kinesis'&&resource.kind==='stream'&&detail?.StreamARN&&<KinesisStreamRecords key={region+'|'+detail.StreamARN+'|'+detail.StreamCreationTimestamp}
      stream={detail} region={region} request={request} busy={busy} t={t} write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&page==='detail'&&service.model==='kinesisvideo'&&resource.kind==='stream'&&currentStream(detail,region)&&<KinesisVideoMedia key={region+'|'+detail.StreamARN} stream={detail} region={region} mediaRequest={directRequest} t={t}/>}
    {!loading&&page==='detail'&&service.model==='timestream-write'&&resource.kind==='table'&&detail?.Arn&&detail.TableName&&detail.DatabaseName&&
      <TimestreamRecords key={region+'|'+detail.Arn+'|'+detail.CreationTime} table={detail} region={region} request={request} t={t} busy={busy} write={()=>{
        if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}
      }}/>}
    {!loading&&complex.map(([k,v])=>section(k,v))}
    {!loading&&service.model==='budgets'&&resource.kind==='budget'&&detail?.BudgetType==='USAGE'&&detail?.BudgetLimit?.Unit==='Bytes'&&
     detail.BudgetName===selected?.BudgetName&&resource.operations.DescribeNotificationsForBudget&&<BudgetUsage
      key={region+'|'+detail.BudgetName} detail={detail} operations={resource.operations} call={call} request={request} busy={busy} t={t} observed={setDetail}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&resourceGroupDetail(service,resource,detail,region)&&<ResourceGroupMembers key={detail.GroupArn}
      name={detail.Name} arn={detail.GroupArn} region={region} request={request} busy={busy} t={t}
      write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
    {!loading&&tags!==null&&<Table variant="container" items={pairs.map(([key,value])=>({key,value}))} trackBy="key" empty={<Box textAlign="center" color="inherit">{t('No tags','タグはありません')}</Box>}
      header={<Header variant="h2" counter={'('+pairs.length+')'} description={t('Tags are written with ','タグは次の操作で書き込みます: ')+[tagOp?.name,untagOp?.name].filter(Boolean).join(t(' and ','、'))+'.'}>{t('Tags','タグ')}</Header>}
      columnDefinitions={[{id:'key',header:t('Key','キー'),cell:tag=>tag.key},{id:'value',header:t('Value','値'),cell:tag=>tag.value||'-'},
       ...(untagOp&&keysMember&&detailTarget(untagOp)?[{id:'remove',header:t('Actions','アクション'),cell:tag=><Button disabled={busy} ariaLabel={t('Remove tag','タグを削除')+' '+tag.key} onClick={()=>removeTag(tag.key)}>{t('Remove','削除')}</Button>}]:[])]}
      footer={tagOp&&tagsMember&&detailTarget(tagOp)?<form onSubmit={e=>{e.preventDefault();addTag()}}><SpaceBetween size="s"><ColumnLayout columns={2}>
       <FormField label={t('Tag key','タグキー')} controlId="catalog-tag-key" errorText={fieldErrors.tagKey}><Input value={tagForm.key} onChange={e=>{setTagForm(f=>({...f,key:e.detail.value}));setFieldErrors({})}}/></FormField>
       <FormField label={<>{t('Tag value','タグ値')}<i>{' - '+t('optional','任意')}</i></>} controlId="catalog-tag-value"><Input value={tagForm.value} onChange={e=>setTagForm(f=>({...f,value:e.detail.value}))}/></FormField>
      </ColumnLayout><Button formAction="submit" disabled={busy} loading={busy}>{t('Add tag','タグを追加')}</Button></SpaceBetween></form>:undefined}/>}
    {confirmModal}{batchModal}
    {service.model==='appconfig'&&service.operations.includes('StartDeployment')&&service.operations.includes('ValidateConfiguration')&&<AppConfigRollout key={region} request={request} region={region} lock={lockCustomReview}/>}
   </SpaceBetween>
  </ContentLayout>;
 }
 const columns=batchDefinition?[
  {id:'name',header:t('Name','名前'),cell:item=>!busy&&batchARN(item)&&batchOperations.describe?
   <Link onFollow={e=>{e.preventDefault();inspect(item)}} href="#">{item.jobDefinitionName}</Link>:item.jobDefinitionName||'-',isRowHeader:true},
  {id:'revision',header:t('Revision','リビジョン'),cell:item=>item.revision??'-'},
  {id:'status',header:t('Status','ステータス'),cell:item=>['ACTIVE','INACTIVE'].includes(item.status)?
   <StatusIndicator type={item.status==='ACTIVE'?'success':'stopped'}>{item.status}</StatusIndicator>:'-'},
  {id:'arn',header:'ARN',cell:item=>batchARN(item)||'-'},
 ]:[// The page of a resource replaces the panel, which would drop the answer to its write.
  {id:'name',header:t('Name','名前'),cell:item=>held||writing||queueDraft?identity(item)||'-':<Link onFollow={e=>{e.preventDefault();inspect(item)}} href="#">{identity(item)||'-'}</Link>,isRowHeader:true},
  ...columnKeys.map(k=>({id:'c-'+k,header:humanize(k),cell:item=>item[k]===undefined||item[k]===null||item[k]===''?'-':display(item[k])})),
  ...(keys.arn&&keys.arn!==keys.name?[{id:'arn',header:'ARN',cell:item=>item[keys.arn]||'-'}]:[])];
 const createButton=createOp&&<Button variant="primary" disabled={busy||!!parentResource&&!parent} onClick={openCreate}>{createLabel}</Button>;
 return <ContentLayout header={catalogHeader}>
  <SpaceBetween size="l">
   {picker}
   {resources}
   {service.model==='ce' && service.queries?.GetCostAndUsage && <CostExplorer key={region} call={call} queries={service.queries} t={t}/>}
   {['mgh','discovery'].includes(service.model)&&<MigrationHub key={region+'|'+service.model} request={request} region={region} discovery={service.model==='discovery'} t={t}
     write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);
        return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>}
   {dataExchangeAvailable(service) && <DataExchangeAssets key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='b2bi' && ['StartTransformerJob','GetTransformerJob'].every(op=>service.operations.includes(op)) && <B2BIJobs key={region} region={region} request={request}/>}
   {auditManagerAvailable(service) && <AuditManager key={region} region={region} request={request}/>}
   {service.model==='athena' && ['StartQueryExecution','GetQueryExecution','StopQueryExecution','GetQueryResults','ListQueryExecutions'].every(op=>service.operations.includes(op)) && <AthenaQueries key={region} region={region} request={request}/>}
   {service.model==='managedblockchain' && fabricOperations.every(op=>service.operations.includes(op)) && <ManagedBlockchainFabric key={'ManagedBlockchainFabric|'+region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='managedblockchain' && invitationOperations.every(op=>service.operations.includes(op)) && <ManagedBlockchainInvitations key={'ManagedBlockchainInvitations|'+region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='cleanrooms' && cleanRoomsOperations.every(op=>service.operations.includes(op)) && <CleanRoomsQueries key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='greengrassv2' && greengrassOperations.every(op=>service.operations.includes(op)) && <GreengrassV2 key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='dlm' && <DlmSchedules key={region} region={region} request={request}/>}
   {mgnPanel(service) && <MGNServers key={region} region={region} request={request} t={t} onPending={onPanelPending}/>}
   {service.model==='m2' && m2VersionOperations.every(op=>service.operations.includes(op)) && <M2ApplicationVersions key={region} region={region} request={request} busy={busy} write={lockCustomReview}/>}
   {service.model==='autoscaling' && autoScalingGroupOperations.every(op=>service.operations.includes(op)) && <AutoScalingGroups key={region} region={region} request={request}/>}
   {maciePanel(service) && <MacieJobs key={region} region={region} request={request} t={t}/>}
   {quickSightPanel(service) && <QuickSightPanel key={region} region={region} request={request} account={service.account} t={t}/>}
   {nsmPanel(service) && <NetworkSecurityManager key={region} region={region} request={request} t={t}/>}
   {service.model==='glue' && ['StartJobRun','GetJobRun','GetJobRuns'].every(op=>service.operations.includes(op)) && <GlueJobRuns key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='license-manager' && ['UpdateLicenseSpecificationsForResource','ListAssociationsForLicenseConfiguration','ListUsageForLicenseConfiguration','ListLicenseSpecificationsForResource'].every(op=>service.operations.includes(op)) &&
    <LicenseAssociations key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='keyspaces' && ['ListKeyspaces','ListTables','ListTypes','GetTable','GetType','UpdateTable','CreateKeyspace'].every(op=>service.operations.includes(op)) && <KeyspacesSchema key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='sso-admin' && ['ListInstances','ListPermissionSets','CreateAccountAssignment','DeleteAccountAssignment','ListAccountAssignments','ListAccountAssignmentCreationStatus','ListAccountAssignmentDeletionStatus'].every(op=>service.operations.includes(op)) && <IdentityCenterAssignments key={region} region={region} request={request}/>}
   {service.model==='outposts' && ['GetSiteAddress','UpdateSiteAddress'].every(op=>service.operations.includes(op)) && <OutpostsSites key={region} region={region} request={request} onPending={onPanelPending}/>}
   {workMailPanel(service) && <WorkMailUsers key={'workmail-'+region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='detective' && ['CreateMembers','ListMembers','DeleteMembers'].every(op=>service.operations.includes(op)) && <DetectiveMembers key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='outposts' && ['ListAssets','ListAssetInstances'].every(op=>service.operations.includes(op)) && <OutpostsAssets key={'assets-'+region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='ecs'&&ecsOperations.every(op=>service.operations.includes(op))&&
    <ECSWorkloads key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='ivs'&&ivsOperations.every(op=>service.operations.includes(op))&&
    <IVSChannels key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='apprunner'&&appRunnerOperations.every(op=>service.operations.includes(op))&&
    <AppRunnerServices key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='sagemaker' && (()=>{const project=service.resources.find(r=>r.kind==='project'),domain=service.resources.find(r=>r.kind==='domain');
    return project?.operations.list&&domain?.operations.list&&domain.operations.read&&<SageMakerStudio key={region} region={region} call={call} projects={{list:project.operations.list}} domains={{list:domain.operations.list,read:domain.operations.read}}/>})()}
   {imageBuilderService(service) && <ImageBuilderBuilds key={region} region={region} request={request} onPending={onPanelPending}/>}
   {medicalImagingService(service) && <MedicalImagingImageSets key={region} region={region} request={request} onPending={onPanelPending}/>}
   {thinClientService(service) && <ThinClientEnvironments key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='entityresolution' && service.operations.includes('GenerateMatchId') && <EntityResolution key={region} region={region} request={request}/>}
   {service.model==='comprehend' && ['ListDocumentClassifiers','ListDocumentClassificationJobs'].every(op=>service.operations.includes(op)) && <ComprehendClassification key={region} region={region} request={request}/>}
   {service.model==='personalize' && ['CreateDatasetImportJob','CreateSolutionVersion','CreateCampaign','ListCampaigns'].every(op=>service.operations.includes(op)) && <PersonalizeWorkflow key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='braket' && ['GetDevice','SearchQuantumTasks'].every(op=>service.operations.includes(op)) && <BraketTasks key={region} region={region} request={request}/>}
   {service.model==='workspaces-web' && ['AssociateUserSettings','DisassociateUserSettings','AssociateNetworkSettings','DisassociateNetworkSettings'].every(op=>service.operations.includes(op)) &&
    <SecureBrowser key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='sesv2' && service.operations.includes('SendEmail') && <SESMail key={region} region={region} request={request} onSaving={onPanelPending}/>}
   {service.model==='pinpoint-sms-voice-v2' && ['DescribeSenderIds','DescribePools','ListPoolOriginationIdentities','SendTextMessage','PutMessageFeedback'].every(op=>service.operations.includes(op)) && <SMSMessaging key={region} region={region} request={request} onPending={onPanelPending}/>}
   {pushPanel(service) && <PushMessaging key={region} region={region} request={request} t={t}/>}
   {appStreamUsersPanel(service) && <AppStreamUsers key={region} region={region} request={request} t={t}/>}
   {service.model==='ssm-incidents' && ['ListIncidentRecords','GetIncidentRecord','ListTimelineEvents','ListRelatedItems','ListReplicationSets','GetReplicationSet'].every(op=>service.operations.includes(op)) && <IncidentManager key={region} region={region} request={request}/>}
   {service.model==='xray' && ['GetTraceSummaries','BatchGetTraces'].every(op=>service.operations.includes(op)) && <XRayTraces key={region} region={region} request={request}/>}
   {service.model==='iot' && iotCertificateOperations.every(op=>service.operations.includes(op)) && <IoTCertificates key={'IoTCertificates|'+region} region={region} request={request}/>}
   {service.model==='qbusiness' && qBusinessOperations.every(op=>service.operations.includes(op)) && <QBusinessDocuments key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='mediaconnect' && mcFlowOperations.every(op=>service.operations.includes(op)) && <MediaConnectFlows key={region} region={region} request={request}/>}
   {service.model==='cloudsearch' && ['DefineIndexField','DescribeIndexFields','DeleteIndexField','IndexDocuments','DescribeDomains'].every(op=>service.operations.includes(op)) && <CloudSearchIndex key={region} region={region} request={request}/>}
   {service.model==='opensearch' && ['DescribeDomain','CreateIndex','GetIndex','UpdateIndex','DeleteIndex'].every(op=>service.operations.includes(op)) && <OpenSearchIndexes key={region} region={region} request={request}/>}
   {service.model==='eks' && eksPanelOperations.every(op=>service.operations.includes(op)) && <EKSClusters key={region} region={region} request={request}/>}
   {auroraPanel(service) && <Aurora key={region} region={region} request={request} t={t}/>}
   {schedulePanel(service) && <MediaLiveSchedule key={region} region={region} request={request} t={t}/>}
   {service.model==='emr' && emrOperations.every(op=>service.operations.includes(op)) && <EmrClusters key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='rds' && docdbOperations.every(op=>service.operations.includes(op)) && <DocDBLifecycle key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='iot' && iotJobsOperations.every(op=>service.operations.includes(op)) && <IoTJobs key={'IoTJobs|'+region} region={region} account={service.account} request={request} onPending={onPanelPending}/>}
   {service.model==='lexv2-models' && lexOperations.slice(0, 3).every(op=>service.operations.includes(op)) && <LexConversation key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='shield' && ['GetSubscriptionState','DescribeSubscription','ListProtections'].every(op=>service.operations.includes(op)) && <ShieldSubscription key={region} region={region} request={request}/>}
   {service.model==='globalaccelerator' && gaOperations.every(op=>service.operations.includes(op)) && <GlobalAcceleratorListeners key="globalaccelerator" request={request} onPending={onPanelPending}/>}
   {service.model==='mediatailor' && mtOperations.every(op=>service.operations.includes(op)) && <MediaTailorPlayback key={region} region={region} request={request}/>}
   {service.model==='fms' && ['GetAdminAccount','ListPolicies','PutPolicy','ListComplianceStatus','GetComplianceDetail'].every(op=>service.operations.includes(op)) && <FirewallManager key={region} region={region} account={service.account} request={request} onSaving={onPanelPending}/>}
   {service.model==='securityhub' && ['DescribeHub','GetFindings','BatchUpdateFindings','ListMembers','DescribeStandards'].every(op=>service.operations.includes(op)) && <SecurityHubFindings key={region} region={region} request={directRequest}/>}
   {service.model==='devicefarm' && dfOperations.every(op=>service.operations.includes(op)) && <DeviceFarmPools key="devicefarm" request={request} onPending={onPanelPending}/>}
   {service.model==='networkmanager' && cwanOperations.every(op=>service.operations.includes(op)) && <CloudWANPanel key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='network-firewall' && nfOperations.every(op=>service.operations.includes(op)) && <NetworkFirewalls key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='odb' && odbOperations.every(op=>service.operations.includes(op)) && <OdbClusters key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='events' && service.operations.includes('PutEvents') && <EventDeliveries key={region} region={region} request={request}/>}
   {service.model==='iotsitewise' && ['ListAssetModels','ListAssets','DescribeAsset','GetAssetPropertyValue'].every(op=>service.operations.includes(op)) && <SiteWiseAssets key={region} region={region} request={request}/>}
   {agentCorePanel(service) && <AgentCoreRuntimes key={region} region={region} request={request} t={t} onPending={onPanelPending}/>}
   {service.model==='memorydb' && ['DescribeClusters','DescribeACLs','DeleteCluster'].every(op=>service.operations.includes(op)) && <MemoryDBClusters key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='devops-agent' && ['CreateBacklogTask','GetBacklogTask','ListExecutions','ListJournalRecords'].every(op=>service.operations.includes(op)) &&
    <DevOpsInvestigations key={region} region={region} request={request} t={t} onPending={onPanelPending}/>}
   {connectPanel(service) && <ConnectTasks key={region} region={region} request={request} t={t}/>}
   {service.model==='guardduty' && ['ListDetectors','ListFindings','GetFindings','CreateSampleFindings','ArchiveFindings','UnarchiveFindings','ListMembers','CreateMembers','DeleteMembers'].every(op=>service.operations.includes(op)) && <GuardDutyFindings key={region} region={region} request={request}/>}
   {service.model==='location' && ['ListGeofenceCollections','ListTrackers','PutGeofence','ListGeofences','BatchDeleteGeofence','BatchUpdateDevicePosition','ListDevicePositions','ListTrackerConsumers','AssociateTrackerConsumer','DisassociateTrackerConsumer','DescribeGeofenceCollection'].every(op=>service.operations.includes(op)) && <LocationTracking key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='forecast' && ['ListDatasets','ListDatasetGroups','DescribeDatasetGroup','UpdateDatasetGroup','CreateDatasetImportJob','DescribeDatasetImportJob','ListDatasetImportJobs','DeleteDatasetImportJob'].every(op=>service.operations.includes(op)) && <ForecastImports key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='gameliftstreams' && ['ListStreamGroups','GetStreamGroup','UpdateStreamGroup','ListApplications','AddStreamGroupLocations','RemoveStreamGroupLocations','AssociateApplications','DisassociateApplications'].every(op=>service.operations.includes(op)) && <GameLiftStreamsGroups key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='amp' && ['ListWorkspaces','CreateAlertManagerDefinition','DescribeAlertManagerDefinition','PutAlertManagerDefinition','DeleteAlertManagerDefinition'].every(op=>service.operations.includes(op)) && <ManagedPrometheus key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='tnb' && ['ListSolFunctionPackages','ListSolNetworkPackages','ListSolNetworkInstances','PutSolFunctionPackageContent','GetSolFunctionPackageDescriptor','CreateSolNetworkInstance','DeleteSolNetworkInstance'].every(op=>service.operations.includes(op)) && <TelcoNetworkBuilder key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='omics' && ['ListReferenceStores','StartReferenceImportJob','GetReferenceImportJob','ListReferenceImportJobs','ListReferences','GetReferenceMetadata','GetReference','DeleteReference'].every(op=>service.operations.includes(op)) && <OmicsReferences key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='backup' && ['ListBackupVaults','ListRecoveryPointsByBackupVault','StartBackupJob','StartRestoreJob','DescribeRestoreJob','DeleteRecoveryPoint','ListBackupJobs','ListRestoreJobs'].every(op=>service.operations.includes(op)) &&
    <BackupRecovery key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='artifact' && ['ListReports','GetReportMetadata','ListCustomerAgreements'].every(op=>service.operations.includes(op)) && <ArtifactDocuments key="artifact" request={request}/>}
   {codeDeployPanel(service) && <CodeDeployDeployments key={region} region={region} request={request}/>}
   {service.model==='elasticache' && elastiCacheOperations.every(op=>service.operations.includes(op)) && <ElastiCacheCaches key={region} region={region} request={request}/>}
   {service.model==='servicecatalog' && ['SearchProductsAsAdmin','ListProvisioningArtifacts','ScanProvisionedProducts','ProvisionProduct','TerminateProvisionedProduct'].every(op=>service.operations.includes(op)) && <ServiceCatalog key={region} region={region} request={request}/>}
   {codeBuildPanel(service) && <CodeBuildBuilds key={region} region={region} request={request} t={t} onSaving={onPanelPending}/>}
   {cloudDirectoryPanel(service) && <CloudDirectoryGraph key={region} region={region} request={request} t={t}/>}
   {service.model==='fis' && FIS_OPERATIONS.every(op=>service.operations.includes(op)) && <FISExperiments key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='securitylake' && securityLakeOperations.every(op=>service.operations.includes(op)) && <SecurityLakePanel key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='dms' && dmsOperations.every(op=>service.operations.includes(op)) && <DmsReplication key={region} region={region} request={request} onPending={onPanelPending}/>}
   {wspPanel(service) && <WorkSpacesNative key={region} region={region} request={request} t={t}/>}
   {/* Bounds stay complete but collapsed, so they do not push the list down. */}
   <ExpandableSection variant="container" headerText={t('Simulator scope','シミュレーターの範囲')} headerDescription={service.bounds.length+' '+t('notes on what this service implements and refuses','件の実装範囲と拒否する操作についての注記')}>
    <ul className="catalog-bounds">{service.bounds.map(b=><li key={b}>{b}</li>)}</ul>
   </ExpandableSection>
   {alerts}
   {service.model==='route53-recovery-cluster'&&arcOperations.every(op=>service.operations.includes(op))&&
    <ArcRoutingControls key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='datazone'&&['SearchListings','ListSubscriptionRequests','ListSubscriptions','CreateListingChangeSet'].every(op=>service.operations.includes(op))&&
    <DataZoneCatalog key={region} region={region} request={request} onPending={onPanelPending}/>}
   {configPanel(service)&&<ConfigRecording key={region} region={region} request={request} t={t}/>}
   {service.model==='storagegateway'&&['ActivateGateway','ListGateways','DescribeGatewayInformation'].every(op=>service.operations.includes(op))&&
    <StorageGatewayPanel key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='controltower'&&['EnableControl','DisableControl','ListEnabledControls','ListControlOperations'].every(op=>service.operations.includes(op))&&
    <ControlTower key={region} region={region} request={request} onPending={onPanelPending}/>}
   {service.model==='codeguruprofiler'&&['ListProfilingGroups','DescribeProfilingGroup','ListProfileTimes','GetProfile'].every(op=>service.operations.includes(op))&&
    <CodeGuruProfiles key={region} region={region} request={request}/>}
   {service.model==='iottwinmaker'&&['ListWorkspaces','ListEntities','GetEntity','ListComponentTypes'].every(op=>service.operations.includes(op))&&
    <TwinMakerEntities key={region} region={region} request={request}/>}
   {service.model==='account' && service.operations.includes('GetAccountInformation') ?
    <AccountProfile key={region} region={region} request={request} onPending={onPanelPending}/> :
    service.model==='savingsplans' && ['DescribeSavingsPlans','DescribeSavingsPlansOfferings','CreateSavingsPlan','ReturnSavingsPlan','DeleteQueuedSavingsPlan'].every(op=>service.operations.includes(op)) ?
    <SavingsPlans key="savingsplans" request={request} onPending={onPanelPending}/> :
    service.model==='health' && ['DescribeEvents','DescribeEventDetails','DescribeAffectedEntities'].every(op=>service.operations.includes(op)) ?
    <HealthEvents key="health" request={request}/> :
    service.model==='marketplace-catalog' && marketplaceOperations.every(op=>service.operations.includes(op)) ?
    <MarketplaceCatalog key="marketplace-catalog" request={request} onPending={onPanelPending}/> :
    (service.model==='marketplace-agreement' && service.operations.includes('SearchAgreements')) ||
    (service.model==='marketplace-entitlement' && service.operations.includes('GetEntitlements')) ?
    <MarketplaceAgreementsPanel key={service.model} model={service.model} request={request} onPending={onPanelPending} t={t}/> :
    service.model==='trustedadvisor' && ['ListRecommendations','GetRecommendation','ListRecommendationResources','ListChecks','UpdateRecommendationLifecycle','BatchUpdateRecommendationResourceExclusion'].every(op=>service.operations.includes(op)) ?
    <TrustedAdvisor key="trustedadvisor" request={request} onPending={onPanelPending}/> :
    service.model==='socialmessaging' && socialOperations.every(op=>service.operations.includes(op)) ?
    <SocialMessaging key={region} region={region} request={request}/> :
    service.model==='compute-optimizer' && ['GetEnrollmentStatus','UpdateEnrollmentStatus','GetEC2InstanceRecommendations'].every(op=>service.operations.includes(op)) ?
    <ComputeOptimizer key={region} region={region} request={request}/> :
    service.model==='payment-cryptography' && PAYMENT_OPERATIONS.every(op=>service.operations.includes(op)) ?
    <PaymentCryptography key={region} region={region} request={request} onPending={onPanelPending}/> :
    service.model==='payment-cryptography-data' ? <PaymentCryptographyData/> :
    service.model==='swf' && swfOperations.every(op=>service.operations.includes(op)) ?
    <SimpleWorkflow key={region} region={region} request={request} onPending={onPanelPending}/> :
    lwPanel(service) ?
    <LaunchWizard key={region} region={region} request={request} onPending={onPanelPending}/> :
    service.model==='polly' && ['PutLexicon','GetLexicon','ListLexicons','DeleteLexicon'].every(op=>service.operations.includes(op)) ?
    <PollyLexicons key={region} region={region} request={request} onPending={onPanelPending}/> : service.model==='lightsail' && ['GetDisks','GetStaticIps','CreateDisk','AllocateStaticIp'].every(op=>service.operations.includes(op)) ?
    <LightsailRecords key={region} region={region} request={request} onPending={onPanelPending}/> : service.model==='sagemaker-a2i-runtime' && a2iOperations.every(op=>service.operations.includes(op)) ?
    <A2IHumanLoops key={region} region={region} request={request} onPending={onPanelPending}/> : service.model==='datapipeline' && service.operations.includes('ListPipelines') ?
    <DataPipelinePanel key={region} region={region} request={request} onPending={onPanelPending}/> : service.model==='efs' && ['DescribeFileSystems','DescribeAccessPoints','DescribeMountTargets'].every(op=>service.operations.includes(op)) ?
    <EFSFileSystems key={region} region={region} request={request} onPending={onPanelPending}/> : service.model==='redshift-data' && redshiftDataOperations.every(op=>service.operations.includes(op)) ?
    <RedshiftStatements key={region} region={region} request={request} onPending={onPanelPending}/> : flinkPanel(service) ?
    <FlinkApplications key={region} region={region} request={request} t={t}/> : devopsGuruPanel(service) ?
    <DevOpsGuruPanel key={region} region={region} request={request}/> :
    service.model==='neptune-graph' && neptuneGraphOperations.every(op=>service.operations.includes(op)) ?
    <NeptuneGraphs key={region} region={region} request={request} onPending={onPanelPending}/> :
    service.model==='notifications' && ['ListNotificationConfigurations','ListEventRules','ListChannels','ListNotificationEvents','GetNotificationEvent'].every(op=>service.operations.includes(op)) ?
    <UserNotifications key={region} region={region} request={request} onPending={onPanelPending}/> :
    service.model==='datasync' && ['ListLocations','ListTasks','ListTaskExecutions','DescribeTaskExecution'].every(op=>service.operations.includes(op)) ?
    <DataSyncTransfers key={region} region={region} request={request} onPending={onPanelPending}/> : medicalPanel(service) ?
    <ComprehendMedicalJobs key={region} region={region} request={request} t={t}/> : chimePanel(service) ?
    <ChimeSDK key={service.model+'-'+region} model={service.model} region={region} request={request} t={t}/> : wsiPanel(service) ?
    <WorkspacesInstances key={region} region={region} request={request} t={t}/> : evsPanel(service) ?
    <EVSEnvironments key={region} region={region} request={request} t={t}/> : service.model==='eks' ? null : service.model!=='discovery'&&resource&&<>
   {appBlock&&crumbs()}
   {!named&&<Tabs activeTabId={resource.kind} onChange={e=>{if(!writing&&!tabPending&&!queueDraft&&!writer.current){setKind(e.detail.activeTabId);setParent('')}}} tabs={service.resources.map(r=>({id:r.kind,label:plural(kindName(r)),disabled:(writing||tabPending||queueDraft)&&r.kind!==resource.kind}))}/>}
   {brokerTab ?
    <MQBrokers key={region} region={region} request={request} onPending={onPanelPending}/> : <>
   {ancestry&&<Box margin={{bottom:'m'}}><FormField label={humanize(ancestry.resource.kind)}><Select selectedOption={grandparent?{value:grandparent,label:grandparent}:null} placeholder={t('Create a parent resource first','先に親リソースを作成してください')} disabled={busy||!grandparents.length}
     onChange={e=>{const value=e.detail.selectedOption.value;setGrandparent(value);setParent('');newSelection();load('','',scope,value)}} options={grandparents.map(p=>{const v=rowId(ancestry.resource,p);return {value:v,label:p[rowKeys(ancestry.resource).name]||v}})}/></FormField></Box>}
   {parentResource&&!(service.model==='elasticbeanstalk'&&(resource.kind==='environment'||resource.kind==='configurationTemplate'))&&<Box margin={{bottom:'m'}}><FormField label={humanize(parentResource.kind)}><Select selectedOption={parent?{value:parent,label:parent}:null} placeholder={t('Create a parent resource first','先に親リソースを作成してください')} disabled={busy||!parents.length}
     onChange={e=>{const value=e.detail.selectedOption.value;setParent(value);newSelection();load('',value)}} options={parents.map(p=>{const pk=rowKeys(parentResource);const v=parentValue(p);return {value:v,label:p[pk.name]||v}})}/></FormField></Box>}
   {scopeMembers.some(m=>m.enum||!['integer','long'].includes(m.type))&&<Box margin={{bottom:'m'}}><ColumnLayout columns={3}>{scopeMembers.filter(m=>m.enum||!['integer','long'].includes(m.type)).map(m=>m.enum
     ?<FormField key={m.name} controlId={'catalog-scope-'+m.name} label={humanize(m.name)} description={official(m.name)}><Select selectedOption={{value:scope[m.name],label:scope[m.name]}} disabled={busy||loading} onChange={e=>{const values={...scope,[m.name]:e.detail.selectedOption.value};setScope(values);newSelection();load('',parent,values)}} options={m.enum.map(v=>({value:v,label:v}))}/></FormField>
     :<FormField key={m.name} controlId={'catalog-scope-'+m.name} label={humanize(m.name)} description={official(m.name)} secondaryControl={<Button disabled={busy||loading||!scope[m.name]} onClick={()=>{newSelection();load('',parent,scope)}}>{t('List','一覧表示')}</Button>}><Input value={scope[m.name]??''} onChange={e=>setScope(v=>({...v,[m.name]:e.detail.value}))}/></FormField>)}</ColumnLayout></Box>}
   {service.model==='resource-explorer-2'&&service.operations.includes('Search')&&<ResourceSearch key={region} request={request} region={region}/>}
   {service.model==='chatbot'&&<ChatbotNotifications request={request}/>}
   {batchQueue&&<BatchQueueEnvironments key={region} region={region} request={request} t={t} queues={counted?items:null} listError={loadError} listing={loading} initial={createdQueue} onDraft={setQueueDraft} onReload={load}/>}
   {service.model==='mediapackage'&&service.operations.includes('ListOriginEndpoints')&&<MediaPackageOrigins key={'mp'+region} kind="endpoints" region={region} request={request}/>}
   {service.model==='mediapackage-vod'&&service.operations.includes('ListPackagingConfigurations')&&<MediaPackageOrigins key={'vod'+region} kind="configurations" region={region} request={request}/>}
   {service.model==='gamelift'&&['ListBuilds','DescribeFleetAttributes','ListCompute'].every(op=>service.operations.includes(op))&&<GameLiftHosting key={region} region={region} request={request}/>}
   {service.model==='wellarchitected'&&resource.kind==='customLens'?<LensLibrary key={region} request={request} region={region} lock={lockCustomReview}/>:wirelessDevicePanel(service,resource)?<WirelessDevices key={region} request={request} region={region} t={t}/>:service.model==='elasticbeanstalk'&&resource.kind==='environment'&&beanstalkOperations.every(op=>service.operations.includes(op))?<BeanstalkEnvironments key={region} request={request} region={region} t={t} busy={busy}
    write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>:service.model==='elasticbeanstalk'&&resource.kind==='configurationTemplate'&&beanstalkTemplateOperations.every(op=>service.operations.includes(op))?<BeanstalkTemplates key={region} request={request} region={region} t={t} busy={busy}
    write={()=>{if(busy||writer.current)return null;const owner=beginCatalogWrite();setBusy(true);return ()=>{endCatalogWrite(owner);if(alive.current)setBusy(false)}}}/>:<SelectableTable label={phrase(many)} rowName={item=>identity(item)} selectable={!!(resource.operations.delete||updateOp)}
    loading={loading} loadingText={t('Loading ','読み込み中: ')+phrase(many)} items={shown} columnDefinitions={columns} trackBy={item=>item[keys.id]||item[keys.arn]||identity(item)}
    selectedItems={chosen} onSelectionChange={e=>setChosen(e.detail.selectedItems)}
    header={<Header counter={counted?'('+items.length+(next?'+':'')+')':undefined} description={<span className="catalog-key">{resource.operations.list?.name}</span>}
     actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" ariaLabel={t('Refresh','更新')} disabled={busy||loading} onClick={()=>load(pager.tokens[pager.index])}/>
      <Button disabled={!pick||busy||batchDefinition&&(!batchOperations.describe||!batchARN(pick))} onClick={()=>inspect(pick)}>{t('View details','詳細を表示')}</Button>
      {canEdit&&<Button disabled={!pick||busy} onClick={()=>editFromList(pick)}>{t('Edit','編集')}</Button>}
      {deregisterButton(pick)}
      {!batchDefinition&&resource.operations.delete&&<Button disabled={!pick||busy} onClick={()=>askRemove(pick)}>{t('Delete','削除')}</Button>}
      {createButton}</SpaceBetween>}>{many}</Header>}
    filter={<TextFilter filteringText={filter} filteringPlaceholder={t('Find ','検索: ')+phrase(many)} filteringAriaLabel={t('Filter loaded ','読み込んだ項目を絞り込む: ')+phrase(many)}
     countText={filter&&counted?shown.length+t(shown.length===1?' match':' matches',' 件一致'):''} onChange={e=>setFilter(e.detail.filteringText)}/>}
    pagination={resource.operations.list?.outputToken||resource.operations.list?.moreResults?<Pagination currentPageIndex={pager.index+1} pagesCount={pager.tokens.length} openEnd={!!next} disabled={loading||busy}
     ariaLabels={{paginationLabel:many,nextPageLabel:t('Next page','次のページ'),previousPageLabel:t('Previous page','前のページ'),pageLabel:n=>t('Page ','ページ ')+n}}
     onChange={e=>turnPage(e.detail.currentPageIndex-1)}/>:undefined}
    empty={scopeMembers.some(m=>!scope[m.name])?<Box textAlign="center" color="inherit">{(names=>t('Enter '+names+' to list '+phrase(many)+'.','一覧表示するには次を入力してください: '+names))(scopeMembers.filter(m=>!scope[m.name]).map(m=>humanize(m.name)).join(', '))}</Box>:loadError?<Box textAlign="center" color="inherit"><SpaceBetween size="xs"><StatusIndicator type="error">{loadError}</StatusIndicator><Button onClick={()=>load(pager.tokens[pager.index])}>{t('Retry','再試行')}</Button></SpaceBetween></Box>
     :<Box textAlign="center" color="inherit"><SpaceBetween size="xs"><b>{t('No ','')+phrase(many)+t('','はありません')}</b>{createOp&&<Button disabled={busy||!!parentResource&&!parent} onClick={openCreate}>{createLabel}</Button>}</SpaceBetween></Box>}
    noMatch={<Box textAlign="center" color="inherit"><SpaceBetween size="xs"><b>{t('No matches','一致する項目はありません')}</b><Button onClick={()=>setFilter('')}>{t('Clear filter','絞り込みを解除')}</Button></SpaceBetween></Box>}/>}
   {confirmModal}{batchModal}
   </>}
   </>}
  </SpaceBetween>
 </ContentLayout>;
}
