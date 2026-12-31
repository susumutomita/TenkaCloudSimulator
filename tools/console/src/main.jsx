import KinesisDataStreams from './kinesis-data-streams.jsx';
import {requestFailure} from './request-failure.mjs';
import {KINESIS_DATA_STREAMS_PRODUCT,kinesisDataStreamsAvailable,kinesisDataStreamsHref,kinesisDataStreamsRoute} from './kinesis-data-streams.mjs';
import AmplifyApps from './amplify-apps.jsx';
import EmulatorResources from './emulator-resources.jsx';
import {capabilitiesForOperator,emulatorList} from './emulator-resources.mjs';
import {AMPLIFY_APPS_PRODUCT,amplifyAppsAvailable,amplifyAppsHref,amplifyAppsRoute} from './amplify-apps.mjs';
import ImageBuilderDefinitions from './image-builder-definitions.jsx';
import {imageBuilderDefinitionsAvailable,imageBuilderDefinitionsHref,imageBuilderDefinitionsRoute} from './image-builder-definitions.mjs';
import CloudTrailTrails from './cloudtrail-trails.jsx';
import {cloudTrailHistoryOnly,cloudTrailTrailsAvailable,cloudTrailTrailsHref,cloudTrailTrailsRoute} from './cloudtrail-trails.mjs';
import AppConfigApplications from './appconfig-applications.jsx';
import {appConfigApplicationsAvailable,appConfigApplicationsHref,appConfigApplicationsRoute} from './appconfig-applications.mjs';
import {TIMESTREAM_PRODUCT_ID, timestreamCatalogLandingHref, timestreamCatalogModelFromHash, timestreamCatalogTableFromHash, timestreamCatalogRegionFromHash} from './timestream-catalog-route.mjs';
import SSMTerminal from './ssm-terminal.jsx';
import Login from './login.jsx';
import { LocaleProvider, useLocale } from './i18n.jsx';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import '@cloudscape-design/global-styles/index.css';
import './console.css';
import AppLayout from '@cloudscape-design/components/app-layout';
import SideNavigation from '@cloudscape-design/components/side-navigation';
import BreadcrumbGroup from '@cloudscape-design/components/breadcrumb-group';
import ContentLayout from '@cloudscape-design/components/content-layout';
import SelectableTable from './selectable-table.jsx';
import Header from '@cloudscape-design/components/header';
import Button from '@cloudscape-design/components/button';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Container from '@cloudscape-design/components/container';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import TextFilter from '@cloudscape-design/components/text-filter';
import Pagination from '@cloudscape-design/components/pagination';
import Modal from '@cloudscape-design/components/modal';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Input from '@cloudscape-design/components/input';
import Textarea from '@cloudscape-design/components/textarea';
import Select from '@cloudscape-design/components/select';
import FileUpload from '@cloudscape-design/components/file-upload';
import Link from '@cloudscape-design/components/link';
import HelpPanel from '@cloudscape-design/components/help-panel';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Tabs from '@cloudscape-design/components/tabs';
import RadioGroup from '@cloudscape-design/components/radio-group';
import LambdaView from './lambda.jsx';
import EC2Readonly from './ec2-readonly.jsx';
import {vpcSubnetAvailable} from './ec2-vpc-subnet.mjs';
import {instanceStackLaunchAvailable,instanceStackLaunchVisible} from './ec2-instance-stack-launch.mjs';
import {vpcNativeSubnetsAvailable,vpcNativeSubnetPublicIPv4Available} from './ec2-native-subnets.mjs';
import VPCResourceView from './ec2-vpc-resource-view.jsx';
import {vpcConsoleAvailability,vpcConsoleHref,vpcConsoleRoute,vpcConsoleSections,vpcConsoleSectionName} from './ec2-vpc-navigation.mjs';
import {vpcSecurityGroupsAvailable} from './ec2-security-groups.mjs';
import {vpcNativeSecurityGroupsAvailable,vpcNativeSecurityGroupRulesAvailable} from './ec2-native-security-groups.mjs';
import {vpcNetworkACLsAvailable} from './ec2-network-acls.mjs';
import {vpcRouteTablesAvailable} from './ec2-route-tables.mjs';
import {vpcNativeRouteTablesAvailable,vpcNativeRouteTableAssociationsAvailable,vpcNativeRouteTableReplacementAvailable,vpcNativeIPv4RoutesLimit} from './ec2-native-route-tables.mjs';
import {internetGatewaysAvailable} from './ec2-internet-gateways.mjs';
import SessionManager from './session-manager.jsx';
import CloudShell from './cloudshell.jsx';
import IAMView from './iam.jsx';
import KMSView from './kms.jsx';
import SQSView from './sqs.jsx';
import DynamoDBView from './dynamodb.jsx';
import NotificationRules from './codestar-notifications.jsx';
import ElasticLoadBalancing from './elb.jsx';
import AutoScalingPlans from './autoscaling-plans.jsx';
import CloudFrontLocal from './cloudfront-local.jsx';
import CloudWatchMetricsView from './cloudwatch-metrics.jsx';
import CloudWatchLogsView from './cloudwatch-logs.jsx';
import CloudWatchAIOps from './cloudwatch-ai-ops.jsx';
import {cloudWatchAIOpsAvailable,cloudWatchAIOpsLegacyCatalogRoute,cloudWatchAIOpsRoute} from './cloudwatch-ai-ops.mjs';
import CreateStack from './cloudformation-create.jsx';
import CloudFormationDetails, {CloudFormationLookup} from './cloudformation-events.jsx';
import SecretsManagerView from './secrets-manager.jsx';
import APIGatewayView from './apigateway.jsx';
import WAFv2View from './wafv2.jsx';
import S3Settings from './s3-settings.jsx';
import S3Multipart from './s3-multipart.jsx';
import Toggle from '@cloudscape-design/components/toggle';
import GCPStorageView from './gcp-storage.jsx';
import AzureQueueView from './azure-queue.jsx';
import {queueReferenceSelection} from './azure-queue-requests.mjs';
import AzureBlobView from './azure-blob.jsx';
import GCPConsoleShell from './gcp-console-shell.jsx';
import AzureConsoleShell from './azure-console-shell.jsx';
import AzureARMView from './azure-arm.jsx';
import ROSAView from './rosa.jsx';
import VMwareCloudView from './vmware-cloud.jsx';
import SakuraNetwork from './sakura-network.jsx';
import SakuraObjectStorage from './sakura-object-storage.jsx';
import SakuraAppRun from './sakura-apprun.jsx';
import SakuraConsole from './sakura-console.jsx';
import SakuraDisks from './sakura-disks.jsx';
import SakuraServers from './sakura-servers.jsx';
import GlobalNavigation from './global-navigation.jsx';
import ConsoleHome from './console-home.jsx';
import {embeddedConsoleCapabilities, embeddedConsoleRoute} from './embedded-scope.mjs';
import CatalogView from './catalog.jsx';
import GCPCatalogView from './gcp-catalog.jsx';
import GCPAppEngineView from './gcp-appengine.jsx';
import GCPDNSView from './gcp-dns.jsx';
import TelcoAutomation from './gcp-telco-automation.jsx';
import {telcoCapabilitiesForPrincipal} from './gcp-telco-automation.mjs';
import LicenseManager from './gcp-license-manager.jsx';
import {licenseCapabilitiesForPrincipal} from './gcp-license-manager.mjs';
import ErrorReportingView from './gcp-error-reporting.jsx';
import GCPProfilerView from './gcp-profiler.jsx';
import FirebaseStorageView from './gcp-firebase-storage.jsx';
import GCPTraceView from './gcp-trace.jsx';
import GCPBatchView from './gcp-batch.jsx';
import GCPCloudSQLView from './gcp-cloudsql.jsx';
import GCPMediaCDNView from './gcp-media-cdn.jsx';
import GCPBigQueryView from './gcp-bigquery.jsx';
import GCPBigtableView from './gcp-bigtable.jsx';
import GCPDataflowView from './gcp-dataflow.jsx';
import GCPMessagingView from './gcp-messaging.jsx';
import {isMessaging,messagingScope} from './gcp-messaging.mjs';
import GCPEarthEngineView from './gcp-earth-engine.jsx';
import {systemsManagerRouteRegion, dnsCapabilitiesForPrincipal, queueCapabilitiesForPrincipal, traceCapabilitiesForPrincipal, cloudWatchHref, cloudWatchLandingService, cloudWatchLandingHref, cloudWatchRouteRegion, cloudWatchSections, isSystemsManagerRoute, systemsManagerHref, systemsManagerSections, serviceFromHash, serviceDescriptor, serviceProduct, providerForService, serviceAvailable, hashForService, sakuraConfiguration, sakuraServerConfiguration, vpcLifecycleAvailable} from './console-navigation.mjs';
import SNSView from './sns.jsx';
import SSMDocuments from './ssm-documents.jsx';
import SSMInventory from './ssm-inventory.jsx';
import {HealthAppointments} from './connect-health-appointments.jsx';
import {ConnectDecisions} from './connect-decisions.jsx';
import {RePostMember} from './repostspace-member.jsx';
import {CodeCatalystProjects} from './codecatalyst.jsx';
import ClaudeWorkspaces from './claude-workspaces.jsx';
import SupportConsole from './support-console.jsx';
import CognitoPasswordConsole from './cognito-password.jsx';
import SimpleDBView from './simpledb.jsx';
import Route53Console from './route53-console.jsx';

const identifier = text => <span className="resource-identifier">{text}</span>;
const regions = ['us-east-1','ap-northeast-1','us-west-2','eu-west-1'];
const readXML = (text) => new DOMParser().parseFromString(text,'application/xml');
const value = (node,name) => node.getElementsByTagName(name)[0]?.textContent || '';
const nodes = (node,name) => [...node.getElementsByTagName(name)];
const keyPath = (bucket,key) => {
  if(key==='.' || key==='..') throw Error('A standalone dot key cannot be addressed safely in this browser. Use an S3 SDK for this key.');
  return '/'+bucket+'/'+encodeURIComponent(key);
};
function SecureParameterValue({decrypt}){
  const {t}=useLocale();
  const [plaintext,setPlaintext]=useState(null);
  const [pending,setPending]=useState(false);
  const [error,setError]=useState('');
  async function toggle(){
    if(plaintext!==null){setPlaintext(null);return}
    setPending(true);setError('');
    try{setPlaintext(await decrypt())}
    catch(e){setError(e.message)}
    finally{setPending(false)}
  }
  return <SpaceBetween size="xs">
    <FormField label={t('Value','値')} errorText={error}>
      <Textarea readOnly rows={4} value={plaintext??'******'}/>
    </FormField>
    <Button loading={pending} onClick={toggle}>{plaintext===null?t('Show','表示'):t('Hide','非表示')}</Button>
  </SpaceBetween>;
}
const standaloneTransport = Object.freeze({
  request: (path, options) => globalThis.fetch(path, options),
  onAuthenticationRequired: () => location.assign('/_simulator/login'),
  onSignedOut: () => location.replace('/_simulator/login'),
});

export function Console({ transport = standaloneTransport } = {}){
  const embedded = typeof TENKA_CONSOLE_EMBED_ONLY !== 'undefined';
  const {request: wire, onAuthenticationRequired, onSignedOut, readOnlyLogs, defaultRegion = 'us-east-1'} = transport;
  const {locale, t} = useLocale();
  // Only locally-created notices are translated; opaque server errors stay verbatim.
  const feedbackPairs = new Map([
    ['Object uploaded.','オブジェクトをアップロードしました。'],
    ['Resource deleted.','リソースを削除しました。'],
    ['Stack deletion started. The stack events show its progress.','スタックの削除を開始しました。進み具合はスタックのイベントで確認できます。'],
    ['Identity policy saved.','IDポリシーを保存しました。'],
    ['Parameter saved.','パラメータを保存しました。'],
    ['Sign out was not confirmed. Your session may still be active. Try Sign out again.','サインアウトを確認できませんでした。セッションが有効な可能性があります。もう一度お試しください。'],
  ]);
  function feedback(text) {
    if (feedbackPairs.has(text)) return t(text,feedbackPairs.get(text));
    return text;
  }
  function notice(message) {
    if (message?.kind==='stack-created') return t('Created stack '+message.name+'.','スタック「'+message.name+'」を作成しました。');
    if (message?.kind==='bucket-created') return t('Bucket “'+message.name+'” created.','バケット「'+message.name+'」を作成しました。');
    return feedback(message);
  }
  const dateTime=text=>text?new Date(text).toLocaleString(locale==='ja'?'ja-JP':'en-US'):'—';

  const routeService=()=>{
    const id=serviceFromHash(location.hash);
    return embedded?embeddedConsoleRoute(id):id;
  };
  const isVpcCreateRoute=()=>{
    const route=vpcConsoleRoute(location.hash);
    return route?.section==='vpcs'&&route.target==='create';
  };
  const [vpcCreating,setVpcCreating]=useState(isVpcCreateRoute);
  const initial=routeService();
  const [cloudStorage,setCloudStorage]=useState({}),[sessionCapabilities,setCapabilities]=useState(null);
  const [service,setService]=useState(initial),[bucket,setBucket]=useState(null),[items,setItems]=useState([]),[selected,setSelected]=useState([]),[filter,setFilter]=useState(''),[page,setPage]=useState(1),[sort,setSort]=useState({sortingField:'name'}),[descending,setDescending]=useState(false);
  const [selectedRegion,setRegion]=useState(()=>{
    if(embedded&&initial==='home')return defaultRegion;
    const amplify=amplifyAppsRoute(location.hash);
    if(amplify!==undefined)return amplify?.region??defaultRegion;
    const kinesis = kinesisDataStreamsRoute(location.hash);
    if(kinesis!==undefined)return kinesis?.region??defaultRegion;
    return ((initial==='vpc'?vpcConsoleRoute(location.hash)?.region:(cloudWatchRouteRegion(location.hash)??systemsManagerRouteRegion(location.hash)??imageBuilderDefinitionsRoute(location.hash)?.region??cloudTrailTrailsRoute(location.hash)?.region??((cloudWatchAIOpsRoute(location.hash)===null||cloudWatchAIOpsLegacyCatalogRoute(location.hash)===null||imageBuilderDefinitionsRoute(location.hash)===null||cloudTrailTrailsRoute(location.hash)===null||appConfigApplicationsRoute(location.hash)===null||timestreamCatalogTableFromHash(location.hash)===null)?null:timestreamCatalogRegionFromHash(location.hash)??cloudWatchAIOpsLegacyCatalogRoute(location.hash)?.region??new URLSearchParams(location.hash.split('?')[1]||'').get('region'))))||defaultRegion);
  }),[principal,setPrincipal]=useState('simulator-admin'),[persistent,setPersistent]=useState(false),[busy,setBusy]=useState(true),[ready,setReady]=useState(false),[identitySelection,setIdentitySelection]=useState(false),[error,setError]=useState(''),[message,setMessage]=useState(''),[modal,setModal]=useState(null),[form,setForm]=useState({}),[modalError,setModalError]=useState(''),[saving,setSaving]=useState(false),[navOpen,setNavOpen]=useState(innerWidth>900),[toolsOpen,setToolsOpen]=useState(false),[detail,setDetail]=useState(null);
  // A location hash updates the ordinary selection, not the server-bound handoff Region.
  const region=sessionCapabilities?.consoleScope?.region??selectedRegion;
  const generation=useRef(0), file=useRef(null), opener=useRef(null), parameterSelection=useRef(null), stackDetailsGeneration=useRef(0);
  const [logsLocation,setLogsLocation]=useState(null);
  const [navigationVersion,setNavigationVersion]=useState(0),[dnsEpoch,setDNSEpoch]=useState(0),[dnsDiscovery,setDNSDiscovery]=useState(null);
  const capabilities=useMemo(()=>capabilitiesForOperator(telcoCapabilitiesForPrincipal(licenseCapabilitiesForPrincipal(traceCapabilitiesForPrincipal(
    queueCapabilitiesForPrincipal(dnsCapabilitiesForPrincipal(sessionCapabilities,dnsEpoch,principal,dnsDiscovery),dnsEpoch,principal,dnsDiscovery),
    dnsEpoch,principal,dnsDiscovery),dnsEpoch,principal,dnsDiscovery),dnsEpoch,principal,dnsDiscovery),principal),[sessionCapabilities,dnsEpoch,principal,dnsDiscovery]);
  const [authenticationRequired,setAuthenticationRequired]=useState(false),[accessError,setAccessError]=useState('');
  const cloudWatchSession={authenticationRequired,principal};
  const aiOpsAvailable=cloudWatchAIOpsAvailable(capabilities,region,cloudWatchSession);
  const aiOpsCurrent=service==='aiops'&&aiOpsAvailable&&cloudWatchAIOpsRoute(location.hash)?.region===region;
  const inCloudWatch=serviceProduct(service)==='cloudwatch';
  // An operator sees a delegated service as the AWS Emulator keeps it.
  // The service catalog places the lists of its services itself.
  const emulatorView=emulatorList(capabilities,service);
  const imageBuilderRoute=imageBuilderDefinitionsRoute(location.hash);
  const imageBuilderVisible=imageBuilderDefinitionsAvailable(capabilities,authenticationRequired,region,principal);
  const imageBuilderCurrent=service==='imagebuilder'&&imageBuilderVisible&&imageBuilderRoute?.region===region;
  const trailRoute=cloudTrailTrailsRoute(location.hash);
  const trailHistoryOnly=cloudTrailHistoryOnly(capabilities,region);
  const trailVisible=trailHistoryOnly||cloudTrailTrailsAvailable(capabilities,authenticationRequired,region,principal);
  const trailCurrent=service==='cloudtrail'&&trailVisible&&trailRoute?.region===region;
  const amplifyRoute=amplifyAppsRoute(location.hash);
  const amplifyPage=amplifyRoute!==undefined;
  const amplifyVisible=amplifyAppsAvailable(capabilities,authenticationRequired,region,principal);
  const amplifyCurrent=service==='amplify'&&amplifyVisible&&amplifyRoute?.region===region;
  const amplifyHref=amplifyCurrent?amplifyAppsHref(region):null;
  const kinesisRoute=kinesisDataStreamsRoute(location.hash);
  const kinesisVisible=kinesisDataStreamsAvailable(capabilities,authenticationRequired,region,principal);
  const kinesisCurrent=service==='kinesis'&&kinesisVisible&&kinesisRoute?.region===region;
  const kinesisHref=kinesisCurrent?kinesisDataStreamsHref(region):null;
  const appConfigRoute=appConfigApplicationsRoute(location.hash);
  const appConfigVisible=appConfigApplicationsAvailable(capabilities,authenticationRequired,region,principal);
  const appConfigCurrent=service==='ssm-appconfig'&&appConfigVisible&&appConfigRoute?.region===region;
  const vpcRoute=service==='vpc'?vpcConsoleRoute(location.hash):null;
  const vpcAvailable=vpcConsoleAvailability(capabilities,authenticationRequired);
  const isStandaloneVpc=service==='vpc'&&vpcRoute?.section!=='vpcs';
  const activeServiceWrite=useRef(null);
  const acquireServiceWrite=useCallback(()=>{
    if(activeServiceWrite.current)return null;
    const lease={};
    activeServiceWrite.current=lease;
    setSaving(true);
    return ()=>{
      if(activeServiceWrite.current!==lease)return;
      activeServiceWrite.current=null;
      setSaving(false);
    };
  },[]);
  function navigateVpc(href,{replace=false}={}){
    if(activeServiceWrite.current || location.hash===href)return;
    const target=vpcConsoleRoute(href);
    if(!target || !vpcAvailable[target.section] || target.region!==region)return;
    if(replace)location.replace(href);
    else location.hash=href;
  }
  const vpcNavItem=section=>({type:'link',text:vpcConsoleSectionName(section,t),href:vpcConsoleHref(region,section)});
  const vpcNav=()=>vpcConsoleSections.filter(section=>vpcAvailable[section]).map(vpcNavItem);
  const breadcrumbResource=vpcRoute?.target&&vpcRoute.target!=='create';
  const vpcBreadcrumbs=()=>{
    const base={text:'VPC',href:vpcConsoleHref(region)};
    if(vpcCreating&&vpcLifecycleAvailable(capabilities))return [base,{text:t('Your VPCs','お使いのVPC'),href:base.href},
      {text:t('Create VPC','VPC を作成'),href:vpcConsoleHref(region,'vpcs','create')}];
    if(!vpcRoute)return [base];
    const {section,target,vpc}=vpcRoute;
    if(section==='vpcs'&&!breadcrumbResource)return [base];
    return [base,{text:vpcConsoleSectionName(section,t),href:vpcConsoleHref(region,section,'',vpc)},
      ...(target&&vpcAvailable[section]?[{text:breadcrumbResource?target:t('Create subnet','サブネットを作成'),
        href:vpcConsoleHref(region,section,target,vpc)}]:[])];
  };
  function followVpc(href){
    if(saving||activeServiceWrite.current)return;
    navigateVpc(href,{replace:vpcCreating&&href===vpcConsoleHref(region)});
  }

  const [showVersions,setShowVersions]=useState(false),[bucketTab,setBucketTab]=useState("objects");
  const change=(key,v)=>setForm(old=>({...old,[key]:v}));
  const stackOverlay = (modal==='identity'||modal==='policy') && form.returnToStack;
  const close=()=>{if(modal==='parameter')setForm({});setModal(stackOverlay?'create-stack':null);requestAnimationFrame(()=>{const previous=opener.current;if(!previous)return;if(previous.node.isConnected){previous.node.focus();return}const match=[...document.querySelectorAll('button')].find(b=>(b.getAttribute('aria-label')||b.textContent.trim())===previous.label&&!b.disabled&&b.getClientRects().length);match?.focus()})};
  const open=(kind,values={})=>{if(saving)return;opener.current={node:document.activeElement,label:document.activeElement?.getAttribute('aria-label')||document.activeElement?.textContent.trim()};setModalError('');setForm(modal==='create-stack'?{...values,returnToStack:true}:values);file.current=null;setModal(kind)};
  const request=useCallback(async(path,options={},identity=principal)=>{
    const r=await wire(path,{...options,headers:{'X-Simulator-Principal':identity,...options.headers}});
    if(r.status===401){onAuthenticationRequired();throw Error('Sign in to continue.');}
    if(!r.ok){const text=await r.text(),xml=readXML(text);throw requestFailure({status:r.status,text,errorType:r.headers.get('X-Amzn-ErrorType'),xmlMessage:value(xml,'Message'),xmlCode:value(xml,'Code')});}
    return r;
  },[principal,wire,onAuthenticationRequired]);
  // An object of the bucket slurm has the path of an AWS PCS request, so S3 is named.
  const s3Request=useCallback((path,options={})=>request(path,{...options,headers:{'X-Simulator-Service':'s3',...options.headers}}),[request]);
  async function signOut(){
    if(saving||!authenticationRequired)return;
    setSaving(true);setAccessError('');
    try{
      const response=await wire('/_simulator/logout',{method:'POST',credentials:'same-origin'});
      if(response.status!==204)throw Error('The server did not confirm sign out ('+response.status+').');
      onSignedOut();
    }catch{setAccessError('Sign out was not confirmed. Your session may still be active. Try Sign out again.');setSaving(false)}
  }
  const invokeRequest=useCallback(async(path,options={})=>{
    const response=await wire(path,{...options,headers:{'X-Simulator-Principal':principal,...options.headers}});
    // A guest application may legitimately return 401. Check host authentication
    // on its own protected endpoint before treating that status as an expired session.
    if(response.status===401)await request('/_simulator/v1/capabilities');
    return response;
  },[principal,request,wire]);
  // Return raw status for the ECR panel to distinguish rejected/stale edits from
  // unverified saves. The private adapter uses only the authenticated browser
  // session and its own Region query, not native selected-principal headers.
  const ecrNativeRequest=useCallback((path,options={})=>wire(path,{...options,
    credentials:'same-origin',redirect:'error',headers:{...options.headers,'X-Simulator-Principal':principal}}),[principal,wire]);
  const ecrSettingsRequest=useCallback((path,options={})=>wire(path,{...options,
    credentials:'same-origin',redirect:'error'}),[wire]);
  // Keep native refusal and missing responses intact. The pane supplies only
  // its fixed same-origin read paths and exact selected Region.
  const amplifyRequest=useCallback((path,options={})=>wire(path,{...options,method:'GET',mode:'same-origin',
    credentials:'same-origin',redirect:'error',headers:{...options.headers,'X-Simulator-Principal':principal}}),[principal,wire]);
  const ssm=async(op,input)=> (await request('/',{method:'POST',headers:{'Content-Type':'application/x-amz-json-1.1','X-Amz-Target':'AmazonSSM.'+op,'X-Simulator-Region':region},body:JSON.stringify(input)})).json();
  const cfn=async(op,input={})=>readXML(await (await request('/',{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Region':region},body:new URLSearchParams({Action:op,Version:'2010-05-15',...input})})).text());
  const secureStringEnabled=capabilities?.services?.ssm?.types?.includes('SecureString')===true;
  async function decryptParameter(){
    const revision=generation.current;
    const {Parameter:p}=await ssm('GetParameter',{Name:detail.Name,WithDecryption:true});
    if(revision!==generation.current||p?.Name!==detail.Name||p.Type!=='SecureString'||p.Version!==detail.Version||typeof p.Value!=='string'){
      throw Error(t('Refresh the parameter and try again.','パラメータを更新して、もう一度お試しください。'));
    }
    return p.Value;
  }
  async function editParameter(){
    const revision=generation.current;
    const hash=location.hash;
    const secure=detail.Type==='SecureString';
    setError('');
    if(secure)setSaving(true);
    try{
      const value=secure?await decryptParameter():detail.Value;
      if(revision!==generation.current||hash!==location.hash)return;
      open('parameter',{name:detail.Name,type:detail.Type,value,...(detail.Description!==undefined?{description:detail.Description}:{}),overwrite:true});
    }catch(e){if(revision===generation.current)setError(e.message)}
    finally{if(secure)setSaving(false)}
  }
  // A count is known only after a list of the selection answers.
  const [counted,setCounted]=useState(false);
  // Every change of what the native list selects calls this: the rows, the
  // count and the page belong to the selection that ends here.
  function resetNativeList(){generation.current++;setItems([]);setPage(1);setCounted(false);setFilter('')}
  // Discovery is presentation only; unavailable routes must not issue native API calls.
  const nativeReads=!emulatorView&&serviceAvailable(service,capabilities);
  async function load(){
    const revision=++generation.current;setBusy(true);setError('');setSelected([]);
    if(!nativeReads||providerForService(service)!=='aws'){setItems([]);setCounted(false);setBusy(false);return;}
    try{
      let list=[];
      if(service==='s3'){
        if(bucket){let token='',versionToken='';do{const query=showVersions?'versions&max-keys=1000'+(token?'&key-marker='+encodeURIComponent(token)+'&version-id-marker='+encodeURIComponent(versionToken):''):'list-type=2&max-keys=1000'+(token?'&continuation-token='+encodeURIComponent(token):'');const xml=readXML(await(await s3Request('/'+bucket+'?'+query)).text());const entries=showVersions?[...xml.documentElement.children].filter(n=>n.localName==='Version'||n.localName==='DeleteMarker'):nodes(xml,'Contents');list.push(...entries.map(n=>({name:value(n,'Key'),size:Number(value(n,'Size')),modified:value(n,'LastModified'),etag:value(n,'ETag'),...(showVersions?{versionId:value(n,'VersionId'),marker:n.localName==='DeleteMarker',latest:value(n,'IsLatest')==='true',id:value(n,'Key')+'\u0000'+value(n,'VersionId')}:{} )})));token=value(xml,showVersions?'NextKeyMarker':'NextContinuationToken');versionToken=value(xml,'NextVersionIdMarker');}while(token&&revision===generation.current)}
        else{const xml=readXML(await(await s3Request('/')).text());list=nodes(xml,'Bucket').map(n=>({name:value(n,'Name'),region:value(n,'BucketRegion'),created:value(n,'CreationDate')})).filter(b=>b.region===region);}
      }else if(service==='ssm'){
        const deepParameter=new URLSearchParams(location.hash.split('?')[1]||'').get('parameter');
        if(deepParameter){const selection=parameterSelection.current;parameterSelection.current=null;const result=await ssm('GetParameter',{Name:deepParameter});if(revision===generation.current){const description=selection?.name===deepParameter&&selection.region===region&&selection.principal===principal?selection.description:undefined;setDetail({...result.Parameter,...(result.Parameter.Type==='SecureString'?{Value:undefined}:{}),...(description!==undefined?{Description:description}:{})});setItems([]);setPage(1);setCounted(false)}return;}
        const scopedParameter=capabilities?.consoleScope?.parameterName;
        // The handoff scope already supplies this exact name. Do not fetch its
        // value merely to render a list, and do not broaden enumeration rights.
        if(scopedParameter){setDetail(null);setItems([{name:scopedParameter}]);setPage(1);setCounted(true);return;}
        let token;do{const result=await ssm('DescribeParameters',token?{NextToken:token}:{});list.push(...result.Parameters.map(p=>({...p,name:p.Name,type:p.Type,version:p.Version,modified:new Date(p.LastModifiedDate*1000).toISOString()})));token=result.NextToken;}while(token&&revision===generation.current)
      }else if(service==='cfn'){const xml=await cfn('DescribeStacks');list=nodes(xml,'StackName').map(n=>({name:n.textContent,status:value(n.parentNode,'StackStatus'),created:value(n.parentNode,'CreationTime'),id:value(n.parentNode,'StackId')}));}
      if(revision===generation.current){setItems(list);setPage(1);setCounted(true)}
    }catch(e){if(revision===generation.current){setItems([]);setCounted(false);setError(e.message)}}finally{if(revision===generation.current)setBusy(false)}
  }
  useEffect(()=>{wire('/_simulator/v1/capabilities').then(async r=>{if(r.status===401){onAuthenticationRequired();return null}if(!r.ok)throw new Error('Could not load service capabilities.');setAuthenticationRequired(r.headers.get('X-Simulator-Authentication')==='required');return r.json()}).then(c=>{if(!c)return;if(embedded)c=embeddedConsoleCapabilities(c);setCapabilities(c);if(c.consoleScope?.region)setRegion(c.consoleScope.region);setPrincipal(c.principal||'simulator-admin');setIdentitySelection(c.identitySelection===true);setPersistent(c.persistence==='file');setCloudStorage(c.cloudStorage||{});setReady(true)}).catch(e=>{setError(e.message);setBusy(false)})},[]);
  // Refresh owner-bound resource discovery when the effective identity changes.
  // The normal capabilities set retains the bootstrap session settings.
  useEffect(()=>{
    if(dnsEpoch===0)return;
    const pending=new AbortController();
    request('/_simulator/v1/capabilities',{signal:pending.signal}).then(response=>response.json()).then(c=>{
      if(!pending.signal.aborted)setDNSDiscovery(current=>current?.epoch>dnsEpoch?current:{epoch:dnsEpoch,principal,value:c.gcpDns,queue:c.azureQueue,trace:c.gcpTrace,license:c.gcpLicenseManager,telco:c.gcpTelcoAutomation,errorReporting:c.gcpErrorReporting,profiler:c.gcpProfiler,firebaseStorage:c.gcpFirebaseStorage,batch:c.gcpBatch,cloudSQL:c.gcpCloudSQL,bigQuery:c.gcpBigQuery,bigtable:c.gcpBigtable,mediaCDN:c.gcpMediaCDN,dataflow:c.gcpDataflow,earthEngine:c.gcpEarthEngine,pubSub:c.gcpPubSub,cloudTasks:c.gcpCloudTasks,cloudScheduler:c.gcpCloudScheduler,vmwareCloud:c.vmwareCloud,rosa:c.rosa,sakuraNetwork:c.sakuraNetwork,sakuraObjectStorage:c.sakuraObjectStorage,sakuraServer:c.sakuraServer});
    }).catch(()=>{/* Previous discovery cannot show for the new identity. */});
    return ()=>pending.abort();
  },[dnsEpoch,principal,request]);
  // A discovery answer replaces the capabilities object. Read again only when
  // a value that decides the read changes.
  useEffect(()=>{if(ready){setDetail(null);setMessage('');load()}},[ready,nativeReads,capabilities?.consoleScope?.parameterName,service,bucket,region,principal,navigationVersion,showVersions]);
  function dismissResourceForm(){setModal(null);setModalError('');setForm({});file.current=null;}
  useEffect(()=>{
    const change=()=>{
      const next=routeService();
      setVpcCreating(isVpcCreateRoute());
      // Malformed named intent must never supply an arbitrary Region to
      // the generic selector, including on Back/Forward or pasted hashes.
      const amplify=amplifyAppsRoute(location.hash),kinesis=kinesisDataStreamsRoute(location.hash);
      const routedRegion=amplify!==undefined?amplify?.region:kinesis!==undefined?kinesis?.region:next==='vpc' ? vpcConsoleRoute(location.hash)?.region||'us-east-1' :
        cloudWatchRouteRegion(location.hash)??systemsManagerRouteRegion(location.hash)??imageBuilderDefinitionsRoute(location.hash)?.region??cloudTrailTrailsRoute(location.hash)?.region??((cloudWatchAIOpsRoute(location.hash)===null||cloudWatchAIOpsLegacyCatalogRoute(location.hash)===null||imageBuilderDefinitionsRoute(location.hash)===null||cloudTrailTrailsRoute(location.hash)===null||appConfigApplicationsRoute(location.hash)===null||timestreamCatalogTableFromHash(location.hash)===null)?null:timestreamCatalogRegionFromHash(location.hash)??cloudWatchAIOpsLegacyCatalogRoute(location.hash)?.region??new URLSearchParams(location.hash.split('?')[1]||'').get('region'));
      if(routedRegion&&(!embedded||next!=='home'))setRegion(routedRegion);
      resetNativeList();setNavigationVersion(v=>v+1);setService(next);
      setBucket(null);setShowVersions(false);setBucketTab('objects');setDetail(null);setSelected([]);dismissResourceForm();
    };
    addEventListener('hashchange',change);
    return()=>removeEventListener('hashchange',change);
  },[]);
  function navigate(next){
    if(embedded&&next!=='cloudwatch'&&embeddedConsoleRoute(next)!==next)return;
    if(next==='amplify'){
      if(saving||activeServiceWrite.current||!amplifyVisible)return;
      const href=amplifyAppsHref(region);
      if(!href)return;
      if(location.hash===href)setNavigationVersion(v=>v+1);
      else location.hash=href;
      return;
    }
    if(next==='kinesis'){
      if(saving||activeServiceWrite.current||!kinesisVisible)return;
      const href=kinesisDataStreamsHref(region);
      if(!href)return;
      if(location.hash===href)setNavigationVersion(v=>v+1);
      else location.hash=href;
      return;
    }
    if(next==='imagebuilder'){
      if(saving||activeServiceWrite.current||!imageBuilderVisible)return;
      const href=imageBuilderDefinitionsHref(region);
      if(href&&location.hash!==href)location.hash=href;
      return;
    }
    if(next==='cloudtrail'){
      if(saving||activeServiceWrite.current||!trailVisible)return;
      const href=cloudTrailTrailsHref(region);
      if(href&&location.hash!==href)location.hash=href;
      return;
    }
    if(next==='ssm-appconfig'){
      if(saving||activeServiceWrite.current||!appConfigVisible)return;
      const href=appConfigApplicationsHref(region);
      if(href&&location.hash!==href)location.hash=href;
      return;
    }
    if(next===TIMESTREAM_PRODUCT_ID){
      if(saving||activeServiceWrite.current)return;
      const href=timestreamCatalogLandingHref(capabilities,region);
      if(href&&location.hash!==href)location.hash=href;
      return;
    }
    if(next==='cloudwatch')next=cloudWatchLandingService(capabilities,region,cloudWatchSession);
    if(saving||activeServiceWrite.current||!(next==='aiops'?aiOpsAvailable:serviceAvailable(next,capabilities)))return;
    if(next==='vpc'){navigateVpc(vpcConsoleHref(region));return;}
    const hash=hashForService(next);if(!hash)return;setVpcCreating(false);resetNativeList();setNavigationVersion(v=>v+1);setService(next);setBucket(null);setShowVersions(false);setBucketTab('objects');setDetail(null);setSelected([]);dismissResourceForm();
    // This transition already committed the React screen. Keep browser history
    // without dispatching a second hashchange that remounts and aborts its reads.
    const href=isSystemsManagerRoute(next)?systemsManagerHref(next,capabilities,region)
      :serviceProduct(next)==='cloudwatch'?cloudWatchHref(next,region):'#'+hash;
    if(href&&location.hash!==href)history.pushState(null,'',href);
  }
  function changeVpcPage(open,viewRegion=region){
    const target=vpcConsoleHref(viewRegion,'vpcs',open?'create':'');
    if(target&&location.hash!==target)history[open?'pushState':'replaceState'](null,'',target);
    setVpcCreating(open);
  }
  function changeRegion(next){
    if(saving||activeServiceWrite.current||capabilities?.consoleScope||next===region)return;
    if(service==='vpc'){
      const target=vpcConsoleHref(next,vpcRoute?.section||'vpcs');
      if(!target)return;
      history.replaceState(null,'',target);
      setVpcCreating(false);
    }
    if(service==='catalog'&&timestreamCatalogTableFromHash(location.hash)!==null){
      const query=new URLSearchParams(location.hash.split('?')[1]);
      query.set('region',next);
      history.replaceState(null,'','#/catalog?'+query);
    }
    if(service==='amplify'){
      const href=amplifyAppsHref(next);
      if(!href||!amplifyRoute)return;
      history.replaceState(null,'',href);
    }
    if(service==='kinesis'){
      const href=kinesisDataStreamsHref(next);
      if(!href||!kinesisRoute)return;
      history.replaceState(null,'',href);
    }
    if(service==='imagebuilder'){
      const href=imageBuilderDefinitionsHref(next);
      if(href)history.replaceState(null,'',href);
    }
    if(service==='cloudtrail'){
      const href=cloudTrailTrailsHref(next);
      if(href)history.replaceState(null,'',href);
    }
    if(service==='ssm-appconfig'){
      // Retain a coherent bookmark while a selected actor cannot open the
      // pane; changing the address alone never enables native requests.
      const href=appConfigApplicationsHref(next);
      if(href)history.replaceState(null,'',href);
    }
    const ssmHref=systemsManagerHref(service,capabilities,next);
    if(ssmHref)history.replaceState(null,'',ssmHref);
    else if(inCloudWatch)history.replaceState(null,'',cloudWatchHref(service,next));
    resetNativeList();setRegion(next);setBucket(null);setShowVersions(false);setBucketTab('objects');setDetail(null);setSelected([]);dismissResourceForm();setError('');setMessage('');
  }
  function openStackHistory(stackName){setDetail({stackName,revision:++stackDetailsGeneration.current});}
  async function inspect(item){
    if(service==='s3'&&!bucket){resetNativeList();setBucket(item.name);setShowVersions(false);setBucketTab('objects');return}
    if(service==='s3'){if(item.marker){open('delete',item);return}open('object',item);return}
    try{if(service==='ssm'){parameterSelection.current={name:item.name,region,principal,description:item.Description};location.hash='/parameters?'+new URLSearchParams({region,parameter:item.name}).toString()}else{openStackHistory(item.id||item.name)} }catch(e){setError(e.message)}
  }
  async function submit(){
    setSaving(true);setModalError('');
    try{
      if(modal==='create-bucket'){
        if(!/^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(form.name||''))throw Error('Use a DNS-compatible bucket name of 3–63 characters.');
        const body=region==='us-east-1'?'':`<CreateBucketConfiguration><LocationConstraint>${region}</LocationConstraint></CreateBucketConfiguration>`;await s3Request('/'+form.name,{method:'PUT',body});setMessage({kind:'bucket-created',name:form.name});
      }else if(modal==='upload'){
        if(!file.current)throw Error('Choose a file.');if(file.current.size>8388608)throw Error('This file exceeds the 8 MiB simulator limit.');if(!form.name)throw Error('Enter an object key.');if(new TextEncoder().encode(form.name).length>1024)throw Error('Object keys must be at most 1024 bytes.');await s3Request(keyPath(bucket,form.name),{method:'PUT',body:file.current,headers:{'Content-Type':file.current.type||'application/octet-stream','Cache-Control':''}});setMessage('Object uploaded.');
      }else if(modal==='delete'){
        if(form.confirmation!==form.name)throw Error('Enter the exact name to confirm deletion.');if(service==='s3')await s3Request(bucket?keyPath(bucket,form.name)+(form.versionId?'?versionId='+encodeURIComponent(form.versionId):''):'/'+form.name,{method:'DELETE'});else if(service==='ssm'){await ssm('DeleteParameter',{Name:form.name});history.replaceState(null,'','#/parameters?'+new URLSearchParams({region}).toString())}else await cfn('DeleteStack',{StackName:form.name});setDetail(null);setMessage(service==='s3'||service==='ssm'?'Resource deleted.':'Stack deletion started. The stack events show its progress.');
      }else if(modal==='object'){
        const r=await s3Request(keyPath(bucket,form.name)+(form.versionId?'?versionId='+encodeURIComponent(form.versionId):''));const url=URL.createObjectURL(await r.blob());const a=document.createElement('a');a.href=url;a.download=form.name.split('/').pop()||'object';a.click();setTimeout(()=>URL.revokeObjectURL(url),1000);setModal(null);return;
      }else if(modal==='identity'){if(!/^[a-zA-Z0-9_-]{1,64}$/.test(form.principal||''))throw Error('Use a 1–64 character principal name.');if(form.principal!==principal){setDNSEpoch(epoch=>epoch+1);setPrincipal(form.principal);resetNativeList();setBucket(null);setShowVersions(false);setBucketTab('objects');setDetail(null);setFilter('');}setModal(stackOverlay && form.principal===principal?'create-stack':null);return;
      }else if(modal==='policy'){
        let document;try{document=JSON.parse(form.policy)}catch{throw Error('Enter valid JSON.');}await request('/_simulator/v1/iam/principals/'+encodeURIComponent(form.principal)+'/policy',{method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify(document)},'simulator-admin');setMessage('Identity policy saved.');
      }else if(modal==='parameter'){
        await ssm('PutParameter',{Name:form.name,Type:form.type||'String',Value:form.value||'',Overwrite:!!form.overwrite,...(Object.hasOwn(form,'description')?{Description:form.description}:{})});setForm({});setDetail(null);setMessage('Parameter saved.');
      }
      setModal(stackOverlay?'create-stack':null);await load();
    }catch(e){setModalError(e.message)}finally{setSaving(false)}
  }
  const cloudWatchPages=cloudWatchSections(capabilities,region,cloudWatchSession);
  const cloudWatchParent=cloudWatchLandingHref(capabilities,region,cloudWatchSession);
  const cloudWatchActive=cloudWatchPages.find(section=>section.id===service);
  const cloudWatchNav=()=>cloudWatchPages.map(({id,href})=>id==='aiops'
    ? {type:'section',text:'AI Operations',items:[{type:'link',href,text:t('Configuration','設定')}]}
    : id==='logs'?{type:'section',text:t('Logs','ログ'),items:[{type:'link',href,text:t('Log management','ログ管理')}]}
    : {type:'link',href,text:t('Metrics and alarms','メトリクスとアラーム')});
  const cloudWatchBreadcrumbs=()=>[
    {text:t('Console Home','コンソールのホーム'),href:'#/home'},
    ...(cloudWatchParent?[{text:'CloudWatch',href:cloudWatchParent}]:[]),
    ...(aiOpsCurrent?[{text:t('AI Operations configuration','AI Operations の設定'),href:cloudWatchActive.href}]:[]),
    ...(service==='logs'&&cloudWatchActive?[{text:t('Log management','ログ管理'),href:cloudWatchActive.href},
      ...(logsLocation?.trail??[]).map((text,index)=>({text,href:logsPageHref(index+1)}))]:[]),
  ];
  // The pages of the Logs view share one route, so the view itself goes back.
  // In a new tab the address of such a page opens the list of log groups.
  const logsPageHref=depth=>cloudWatchActive.href+(depth?'&logs-page='+depth:'');
  function followLogs(href){
    const depth=service==='logs'&&cloudWatchActive?[0,1,2].find(page=>logsPageHref(page)===href):undefined;
    if(!logsLocation||depth===undefined)return false;
    if(!saving)logsLocation.open(depth);
    return true;
  }
  const ssmSections=isSystemsManagerRoute(service)?[
    ...systemsManagerSections(capabilities,region),
    ...(appConfigVisible?[{id:'ssm-appconfig',href:appConfigApplicationsHref(region),en:'AppConfig',ja:'AppConfig'}]:[]),
  ]:[];
  const ssmActive=ssmSections.find(section=>section.id===service);
  const ssmBreadcrumbs=()=>[
    {text:t('Console Home','コンソールのホーム'),href:'#/home'},
    ...(ssmSections[0]?[{text:'AWS Systems Manager',href:ssmSections[0].href}]:[]),
    ...(ssmActive?[{text:t(ssmActive.en,ssmActive.ja),href:ssmActive.href}]:[]),
    ...(service==='ssm'&&detail?[{text:detail.Name,href:location.hash}]:[]),
  ];
  const amplifyApplications=t('Applications','アプリケーション');
  const amplifyBreadcrumbs=()=>[
    {text:t('Console Home','コンソールのホーム'),href:'#/home'},
    ...(amplifyHref?[
      {text:AMPLIFY_APPS_PRODUCT.label,href:amplifyHref},
      {text:amplifyApplications,href:amplifyHref},
    ]:[{text:t('Console unavailable','コンソールは利用できません'),href:'#'}]),
  ];
  const label=amplifyHref?AMPLIFY_APPS_PRODUCT.label:service==='kinesis'?KINESIS_DATA_STREAMS_PRODUCT.label:service==='home'?t('Console Home','コンソールのホーム'):service==='ec2'?'EC2':service==='vpc'?'VPC':service==='sakura-network'?t('Sakura Cloud Network','さくらのクラウド ネットワーク'):service==='sakura-object-storage'?t('Sakura Cloud Object Storage','さくらのオブジェクトストレージ'):service==='sakura-apprun'?'Sakura Cloud AppRun':service==='sakura-disks'?'Sakura Cloud Disks':service==='sakura-servers'?'Sakura Cloud Servers':service==='gcp-storage'?'Google Cloud Storage':service==='azure-blob'?'Azure Blob Storage':service==='azure-queue'?'Azure Queue Storage':service==='azure-arm'?'Azure Resource Manager':service==='rosa-clusters'?'ROSA clusters':service==='vmware-cloud'?'VMware Cloud on AWS':service==='s3'?'Amazon S3':isSystemsManagerRoute(service)?'Systems Manager':service==='cloudshell'?'CloudShell':service==='lambda'?'Lambda':service==='iam'?'IAM':service==='kms'?'Key Management Service':service==='apigateway'?'API Gateway':service==='wafv2'?'AWS WAF':service==='dynamodb'?'DynamoDB':service==='cognito-idp'?'Amazon Cognito':service==='connect-health-appointments'?'Amazon Connect Health':service==='connect-decisions'?'Amazon Connect Decisions':service==='repostspace-member'?'AWS re:Post Private':service==='codecatalyst'?'Amazon CodeCatalyst':service==='claude-platform'?'Claude Platform on AWS':service==='support'?'AWS Support':service==='simpledb'?'Amazon SimpleDB':service==='imagebuilder'?'EC2 Image Builder':service==='cloudtrail'?'CloudTrail':service==='cloudfront'?'CloudFront':service==='elasticloadbalancing'?'Elastic Load Balancing':service==='codestar-notifications'?'AWS CodeStar Notifications':service==='autoscaling-plans'?'AWS Auto Scaling Plans':service==='route53'?'Route 53':service==='sqs'?'Amazon SQS':service==='sns'?'Amazon SNS':inCloudWatch?'CloudWatch':service==='secretsmanager'?'Secrets Manager':service==='cfn'?'CloudFormation':service==='catalog'?t('AWS service catalog','AWS サービスカタログ'):service==='gcp-catalog'?t('Google Cloud service catalog','Google Cloud サービスカタログ'):service==='gcp-appengine'?'App Engine':service==='gcp-dns'?'Cloud DNS':service==='gcp-telco-automation'?'Telecom Network Automation':service==='gcp-license-manager'?'License Manager':service==='gcp-firebase-storage'?'Cloud Storage for Firebase':service==='gcp-error-reporting'?'Error Reporting':service==='gcp-profiler'?'Profiler':service==='gcp-batch'?'Batch':service==='gcp-cloudsql'?'Cloud SQL':service==='gcp-bigquery'?'BigQuery':service==='gcp-bigtable'?'Bigtable':service==='gcp-media-cdn'?'Media CDN':service==='gcp-dataflow'?'Dataflow':isMessaging(service)?serviceDescriptor(service).label:service==='gcp-earth-engine'?'Earth Engine':service==='gcp-trace'?'Trace':t('Console unavailable','コンソールは利用できません');
  const traceScope=ready&&serviceAvailable('gcp-trace',capabilities)?capabilities.gcpTrace:null;
  const traceContext=JSON.stringify([ready,principal,traceScope?.project||'']);
  const title=service==='s3'?(bucket?t('Objects','オブジェクト'):t('General purpose buckets','汎用バケット')):service==='ssm'?t('My parameters','マイパラメータ'):t('Stacks','スタック');
  const primary=()=>open(service==='s3'?(bucket?'upload':'create-bucket'):'parameter',{type:'String'});
  const primaryText=service==='s3'?(bucket?t('Upload','アップロード'):t('Create bucket','バケットを作成')):t('Create parameter','パラメータを作成');
  const filtered=items.filter(i=>Object.values(i).some(v=>String(v).toLowerCase().includes(filter.toLowerCase()))).sort((a,b)=>{const key=sort.sortingField||'name';const av=a[key]??'',bv=b[key]??'';return (typeof av==='number'?av-bv:String(av).localeCompare(String(bv)))*(descending?-1:1)});
  const columns=[{id:'name',header:t('Name','名前'),sortingField:'name',cell:item=><Link onFollow={e=>{e.preventDefault();inspect(item)}} href="#">{item.name}</Link>},...(service==='s3'?(bucket?[...(showVersions?[{id:'version',header:t('Version ID','バージョンID'),cell:i=>identifier(i.versionId)},{id:'type',header:t('Type','タイプ'),cell:i=>i.marker?t('Delete marker','削除マーカー'):t('Object','オブジェクト')},{id:'latest',header:t('Latest version','最新バージョン'),cell:i=>i.latest?t('Yes','はい'):t('No','いいえ')}]:[]),{id:'size',header:t('Size','サイズ'),sortingField:'size',cell:i=>i.size+' B'},{id:'modified',header:t('Last modified','最終更新日時'),cell:i=>dateTime(i.modified)},{id:'etag',header:'ETag',cell:i=>i.etag}]:[{id:'region',header:t('AWS Region','AWSリージョン'),cell:i=>i.region},{id:'created',header:t('Creation date','作成日時'),cell:i=>dateTime(i.created)}]):service==='ssm'?[{id:'tier',header:t('Tier','利用枠'),cell:i=>i.Tier||'—'},{id:'type',header:t('Type','種類'),cell:i=>i.type||'—'},{id:'dataType',header:t('Data type','データ型'),cell:i=>i.DataType||'—'},{id:'modified',header:t('Last modified date','最終変更日'),cell:i=>dateTime(i.modified)}]:[{id:'status',header:t('Status','状態'),cell:i=><StatusIndicator type="success">{i.status}</StatusIndicator>},{id:'created',header:t('Creation date','作成日時'),cell:i=>dateTime(i.created)}])];
  const defaultPolicy=JSON.stringify({Version:'2012-10-17',Statement:[{Effect:'Allow',Action:['s3:ListAllMyBuckets','s3:ListBucket','s3:GetObject'],Resource:'*'}]},null,2);
  const modalTitle=modal==='create-bucket'?t('Create bucket','バケットを作成'):modal==='upload'?t('Upload','アップロード'):modal==='object'?t('Object details','オブジェクトの詳細'):modal==='identity'?t('Choose identity','演習IDを選択'):modal==='policy'?t('Manage identity policy','IDポリシーを管理'):modal==='parameter'?(form.overwrite?t('Edit parameter','パラメータを編集'):t('Create parameter','パラメータを作成')):(bucket?(form.versionId?t('Delete object version','オブジェクトのバージョンを削除'):t('Delete object','オブジェクトを削除')):service==='ssm'?t('Delete parameter','パラメータを削除'):service==='cfn'?t('Delete stack','スタックを削除'):t('Delete bucket','バケットを削除'));
  const pageForm=['create-bucket','upload','parameter'].includes(modal);
  const actionText=modal==='parameter'?(form.overwrite?t('Save changes','変更を保存'):t('Create parameter','パラメータを作成')):primaryText;
  const fields=<SpaceBetween size="l">
    {(modal==='create-bucket'||modal==='upload'||modal==='parameter')&&<FormField label={modal==='create-bucket'?t('Bucket name','バケット名'):modal==='upload'?t('Object key','オブジェクトキー'):t('Name','名前')} constraintText={modal==='upload'?t("Maximum 1024 UTF-8 bytes. Slashes and dot segments are literal key data.","最大1024 UTF-8バイト。スラッシュとドットはキーの文字列として扱います。"):modal==='parameter'?t("Use a name such as /team/hello. Only Standard text parameters are supported.","/team/helloなどの名前を使用してください。Standardのテキストパラメータのみ対応しています。"):t("3–63 lowercase letters, numbers, dots and hyphens.","3〜63文字の英小文字、数字、ドット、ハイフン。")}><Input autoFocus value={form.name||''} readOnly={!!form.overwrite} onChange={({detail})=>change('name',detail.value)}/></FormField>}
    {modal==='create-bucket'&&<FormField label={t('Region','リージョン')}><Select disabled={saving} selectedOption={{label:region,value:region}} options={regions.map(r=>({label:r,value:r}))} onChange={({detail})=>{if(detail.selectedOption.value===region)return;resetNativeList();setRegion(detail.selectedOption.value)}}/></FormField>}
    {modal==='upload'&&<FormField label={t('Choose a file','ファイルを選択')}><FileUpload value={file.current?[file.current]:[]} onChange={({detail})=>{file.current=detail.value[0];setForm(f=>({...f,name:detail.value[0]?.name||f.name}))}} showFileSize i18nStrings={{uploadButtonText:()=> t("Add files","ファイルを追加"),removeFileAriaLabel:i=>t('Remove file ','ファイルを削除 ')+i}} constraintText={t('Maximum 8 MiB. Uploads change the local SQLite state.','最大8 MiB。アップロードはローカルSQLiteの状態を変更します。')}/></FormField>}
    {modal==='parameter'&&<><FormField label={t('Description','説明')} description={form.overwrite&&!Object.hasOwn(form,'description')?t('The current description was not loaded. Leave this field untouched to preserve it, or enter a replacement.','現在の説明は未取得です。変更しなければ保持されます。置き換える場合は入力してください。'):undefined}><Input value={form.description||''} onChange={({detail})=>change('description',detail.value)}/></FormField><FormField label={t('Parameter tier','パラメータ階層')}><RadioGroup value="Standard" items={[{value:'Standard',label:'Standard'},{value:'Advanced',label:'Advanced',disabled:true,description:t('Advanced tier is not implemented in this simulator','このシミュレーターはAdvanced階層に対応していません')}]}/></FormField><FormField label={t('Type','タイプ')}><Select disabled={!!form.overwrite} selectedOption={{label:form.type||'String',value:form.type||'String'}} options={[{label:'String',value:'String'},{label:'StringList',value:'StringList'},{label:'SecureString',value:'SecureString',disabled:!secureStringEnabled,description:secureStringEnabled?undefined:t('Start the simulator with --ssm-key-file to enable encryption.','暗号化を有効にするには --ssm-key-file を指定して起動してください。')}]} onChange={({detail})=>change('type',detail.selectedOption.value)}/></FormField>{form.type==='SecureString'?<FormField label={t('KMS key ID','KMS キー ID')} description={t('Only the local default service key is available.','ローカルのデフォルトサービスキーのみ利用できます。')}><Input readOnly value="alias/aws/ssm"/></FormField>:<FormField label={t('Data type','データ型')}><Select disabled selectedOption={{label:"text",value:"text"}} options={[{label:"text",value:"text"}]}/></FormField>}<FormField label={t('Value','値')}><Textarea rows={5} value={form.value||''} onChange={({detail})=>change('value',detail.value)}/></FormField></>}
    {(modal==='identity'||modal==='policy')&&<FormField label={t('Principal name','演習ID名')}><Input autoFocus value={form.principal||''} onChange={({detail})=>change('principal',detail.value)}/></FormField>}
    {modal==='policy'&&<FormField label={t('Identity policy JSON','IDポリシーJSON')}><Textarea rows={12} value={form.policy||''} onChange={({detail})=>change('policy',detail.value)}/></FormField>}
    {modal==='object'&&<KeyValuePairs columns={1} items={[{label:t('Key','キー'),value:identifier(form.name)},...(form.versionId?[{label:t('Version ID','バージョンID'),value:identifier(form.versionId)}]:[]),{label:t('Size','サイズ'),value:form.size+' B'},{label:'ETag',value:form.etag}]}/>}
    {modal==='delete'&&<><Alert type="warning">{t('Delete','削除')} “{identifier(form.name)}”? {service==='cfn'?t('This deletes the stack and its managed resources.','スタックと管理対象のリソースを削除します。'):bucket?(form.versionId?t("This permanently deletes the selected version and cannot be undone.","選択したバージョンを完全に削除します。この操作は取り消せません。"):t("A versioned bucket adds a delete marker; an unversioned object is permanently deleted.","バージョニング有効時は削除マーカーを追加します。無効時はオブジェクトを完全に削除します。")):t("Buckets must contain no objects, versions or delete markers.","バケット内のオブジェクト、バージョン、削除マーカーはすべて削除する必要があります。")}</Alert><FormField label={identifier(t('Type ','確認のため「')+form.name+t(' to confirm','」と入力'))}><Input autoFocus value={form.confirmation||''} onChange={({detail})=>change('confirmation',detail.value)}/></FormField></>}
  </SpaceBetween>;
  const provider=providerForService(service)||'aws';
  const sakuraScope=sakuraConfiguration(capabilities);
  const sakuraServerScope=sakuraServerConfiguration(capabilities);
  const sakuraServerContext=JSON.stringify(['sakura-servers',principal,navigationVersion,sakuraServerScope?.endpoint]);
  const sakuraContext=JSON.stringify(['sakura',principal,navigationVersion,sakuraScope?.endpoint]);
  const fixedAWSRegion=service==='simpledb'?capabilities?.services?.simpledb?.region:(service==='route53'||service==='support')?'us-east-1':undefined;
  const controls=<GlobalNavigation service={service} capabilities={capabilities} saving={saving}
    onNavigate={navigate} principal={principal} authenticationRequired={authenticationRequired}
    identitySelection={identitySelection} onIdentity={()=>open('identity',{principal})} onSignOut={signOut}
    region={fixedAWSRegion||region} regions={fixedAWSRegion?[fixedAWSRegion]:capabilities?.consoleScope?[capabilities.consoleScope.region]:regions} onRegion={fixedAWSRegion?()=>{}:changeRegion} sessionError={feedback(accessError)}/>;
  const unavailable=<ContentLayout header={<Header variant="h1">{t('Console unavailable','コンソールは利用できません')}</Header>}><Alert type="info">{t('Choose an implemented service from Services. The requested console or provider scope is not available.','サービスから実装済みの機能を選択してください。指定されたコンソールまたはプロバイダー設定は利用できません。')}</Alert></ContentLayout>;
  const nativeContent=service==='cfn'&&(modal==='create-stack'||stackOverlay)?<CreateStack key={JSON.stringify([region,principal,navigationVersion])}
      request={request} region={region} cfn={cfn} acquireWrite={acquireServiceWrite} onDismiss={close}
      onCreated={name=>{
        close();
        setFilter('');
        setMessage({kind:'stack-created',name});
        openStackHistory(name);
        void load();
      }}/>:amplifyCurrent?<AmplifyApps request={amplifyRequest} capabilities={capabilities}
    authenticationRequired={authenticationRequired} region={region} principal={principal} scopeKey={navigationVersion}/>
    :kinesisCurrent?<KinesisDataStreams request={request} capabilities={capabilities} busy={saving} acquireWrite={acquireServiceWrite}
    authenticationRequired={authenticationRequired} region={region} principal={principal} scopeKey={navigationVersion}/>:service==='cognito-idp'?<CognitoPasswordConsole key={JSON.stringify([region,principal,navigationVersion])} capabilities={capabilities}/>:service==='cloudfront'?<CloudFrontLocal key={JSON.stringify([region,principal,navigationVersion])} request={request} onSaving={setSaving}/>:service==='elasticloadbalancing'?<ElasticLoadBalancing key={JSON.stringify([region,principal,navigationVersion])} region={region} request={request} onSaving={setSaving}/>:service==='codestar-notifications'?<NotificationRules key={JSON.stringify([region,principal,navigationVersion])} region={region} request={request} onSaving={setSaving}/>:service==='autoscaling-plans'?<AutoScalingPlans key={JSON.stringify([region,principal,navigationVersion])} region={region} request={request} onSaving={setSaving}/>:service==='connect-health-appointments'?<HealthAppointments
    key={JSON.stringify([region,principal,navigationVersion])} region={region} request={invokeRequest} onSaving={setSaving}/>:service==='connect-decisions'?<ConnectDecisions
    key={JSON.stringify([region,principal,navigationVersion])} region={region} request={invokeRequest} onSaving={setSaving}/>:service==='repostspace-member'?<RePostMember
    key={JSON.stringify([region,principal,navigationVersion])} region={region} request={invokeRequest} onSaving={setSaving}/>:service==='codecatalyst'?<CodeCatalystProjects
    key={JSON.stringify([region,principal,navigationVersion])} request={invokeRequest} onSaving={setSaving}/>:service==='claude-platform'?<ClaudeWorkspaces
    key={JSON.stringify([region,principal,navigationVersion])} region={region} request={invokeRequest} onSaving={setSaving}/>:service==='support'?<SupportConsole key={principal+'|'+navigationVersion} request={invokeRequest} onSaving={setSaving} authenticationRequired={authenticationRequired}/>:service==='route53'?<Route53Console key={principal+'|'+navigationVersion} request={request} capabilities={capabilities} authenticationRequired={authenticationRequired} onSaving={setSaving}/>:service==='simpledb'?<SimpleDBView key={principal+'|'+navigationVersion} request={request} canSelect={capabilities?.services?.simpledb?.operations?.includes('Select') === true} canDelete={capabilities?.services?.simpledb?.operations?.includes('DeleteAttributes') === true}/>:service==='ssm-inventory'?<SSMInventory key={principal+'|'+navigationVersion} scope={capabilities?.consoleScope}/>:service==='ssm-documents'?<SSMDocuments key={region+'|'+principal+'|'+navigationVersion} region={region} request={request}/>:service==='cloudshell'?<CloudShell key={region} region={region}/>:service==='ssm-session'?<SessionManager key={region+'|'+principal+'|'+navigationVersion} scope={capabilities?.consoleScope}/>:isStandaloneVpc?<VPCResourceView key={[region,principal,navigationVersion].join('|')} route={vpcRoute} region={region}
    request={request} capabilities={capabilities} authenticationRequired={authenticationRequired} available={vpcAvailable}
    acquireWrite={acquireServiceWrite} navigate={navigateVpc}/>:(service==='ec2'||service==='vpc')?<EC2Readonly key={service+'|'+region+'|'+principal+'|'+navigationVersion} kind={service} region={region} request={request} sessionInstance={capabilities?.consoleScope?.instanceId} onSession={()=>navigate('ssm-session')} defaultImage={capabilities?.services?.ec2?.instanceStackImageId}
    onCreateVpc={()=>navigateVpc(vpcConsoleHref(region,'vpcs','create'))} instanceStackLaunchVisible={service==='ec2'&&instanceStackLaunchVisible(capabilities,authenticationRequired,principal)} instanceStackLaunchAllowed={service==='ec2'&&instanceStackLaunchAvailable(capabilities,authenticationRequired,principal)} vpcLifecycle={vpcLifecycleAvailable(capabilities)} vpcDetailsCapabilities={service==='vpc'?capabilities:undefined} vpcDetailsAuthenticationRequired={service==='vpc'&&authenticationRequired}
    initialVpcCreate={service==='vpc'&&vpcCreating} initialVpcId={service==='vpc'&&breadcrumbResource?vpcRoute.target:''} onVpcCreateView={changeVpcPage} vpcSubnet={service==='vpc'&&vpcSubnetAvailable(capabilities,authenticationRequired,principal)} vpcNativeSubnets={service==='vpc'&&vpcNativeSubnetsAvailable(capabilities,authenticationRequired)} vpcNativeSubnetPublicIPv4={service==='vpc'&&vpcNativeSubnetPublicIPv4Available(capabilities,authenticationRequired)} vpcSecurityGroups={service==='vpc'&&vpcSecurityGroupsAvailable(capabilities,authenticationRequired)} vpcNativeSecurityGroups={service==='vpc'&&vpcNativeSecurityGroupsAvailable(capabilities,authenticationRequired)} vpcNativeSecurityGroupRules={service==='vpc'&&vpcNativeSecurityGroupRulesAvailable(capabilities,authenticationRequired)} vpcNetworkACLs={service==='vpc'&&vpcNetworkACLsAvailable(capabilities,authenticationRequired)} vpcRouteTables={service==='vpc'&&vpcRouteTablesAvailable(capabilities,authenticationRequired)} vpcNativeRouteTables={service==='vpc'&&vpcNativeRouteTablesAvailable(capabilities,authenticationRequired)} vpcNativeRouteAssociations={service==='vpc'&&vpcNativeRouteTableAssociationsAvailable(capabilities,authenticationRequired)} vpcNativeRouteReplacement={service==='vpc'&&vpcNativeRouteTableReplacementAvailable(capabilities,authenticationRequired)} vpcNativeIPv4RouteLimit={service==='vpc'?vpcNativeIPv4RoutesLimit(capabilities,authenticationRequired):0} vpcInternetGateways={service==='vpc'&&internetGatewaysAvailable(capabilities,authenticationRequired)} onSaving={setSaving}/>:service==='imagebuilder'?<ImageBuilderDefinitions request={request} capabilities={capabilities} authenticationRequired={authenticationRequired} region={region} principal={principal} scopeKey={navigationVersion}/>:service==='cloudtrail'?<CloudTrailTrails key={region+'|'+principal+'|'+navigationVersion} capabilities={capabilities} authenticationRequired={authenticationRequired} region={region} principal={principal} request={request}/>:service==='ssm-appconfig'?<AppConfigApplications key={region+'|'+principal+'|'+navigationVersion} capabilities={capabilities} authenticationRequired={authenticationRequired} region={region} principal={principal} request={request}/>:service==='home'?<ConsoleHome capabilities={capabilities} onNavigate={navigate} region={region} authenticationRequired={authenticationRequired} principal={principal}/>:service==='wafv2'?<WAFv2View key={region+'|'+principal+'|'+navigationVersion} region={region} request={request} onSaving={setSaving}/>:service==='catalog'?<CatalogView key={region+'|'+principal+'|'+navigationVersion} region={region} request={request} mediaRequest={invokeRequest} ecrNativeRequest={ecrNativeRequest} ecrSettingsRequest={ecrSettingsRequest} authenticationRequired={authenticationRequired} principal={principal} catalog={capabilities?.services?.catalog} capabilities={capabilities} initialTimestreamModel={timestreamCatalogModelFromHash(location.hash)} initialTimestreamTable={timestreamCatalogTableFromHash(location.hash)} initialAIOpsCatalog={!!cloudWatchAIOpsLegacyCatalogRoute(location.hash)} onSaving={setSaving}/>:service==='dynamodb'?<DynamoDBView key={region+'|'+principal+'|'+navigationVersion} region={region} request={request} onSaving={setSaving}/>:service==='sns'?<SNSView key={region+'|'+principal+'|'+navigationVersion} region={region} request={request} onSaving={setSaving}/>:service==='sqs'?<SQSView key={region+'|'+principal+'|'+navigationVersion} region={region} request={request} onSaving={setSaving}/>:service==='cloudwatch'?<CloudWatchMetricsView key={region+'|'+principal+'|'+navigationVersion} region={region} request={request}/>:service==='aiops'?<CloudWatchAIOps
    request={request} capabilities={capabilities} region={region} authenticationRequired={authenticationRequired} principal={principal} scopeKey={navigationVersion}/>:service==='logs'?<CloudWatchLogsView key={region+principal+navigationVersion} region={region} request={request} onSaving={setSaving} onLocation={setLogsLocation} readOnly={readOnlyLogs}/>:service==='secretsmanager'?<SecretsManagerView key={region+principal+navigationVersion} region={region} request={request} onSaving={setSaving}/>:service==='kms'?<KMSView key={region+principal+navigationVersion} region={region} principal={principal} request={request} onSaving={setSaving}/>:service==='apigateway'?<APIGatewayView key={region+principal+navigationVersion} region={region} request={request} invokeRequest={invokeRequest} onSaving={setSaving}/>:service==='iam'?<IAMView key={principal+navigationVersion} request={request} onSaving={setSaving} onLambda={()=>navigate('lambda')}/>:service==='lambda'?<LambdaView key={region+principal+navigationVersion} region={region} request={request} onSaving={setSaving} onIAM={()=>navigate('iam')}/>:pageForm?<ContentLayout header={<Header variant="h1">{modalTitle}</Header>}><form onSubmit={e=>{e.preventDefault();submit()}}><Form errorText={modalError} actions={<SpaceBetween direction="horizontal" size="xs"><Button formAction="none" disabled={saving} onClick={close}>{t('Cancel','キャンセル')}</Button><Button variant="primary" formAction="submit" loading={saving}>{actionText}</Button></SpaceBetween>}><Container header={<Header variant="h2">{modal==='create-bucket'?t('General configuration','全般設定'):modal==='upload'?t('Files and folders','ファイルとフォルダー'):t('Parameter details','パラメータの詳細')}</Header>}><SpaceBetween size="l"><Alert type="info">{t("Only the documented simulator subset is available. Unsupported AWS settings cannot be enabled.","ドキュメントに記載された機能のみ利用できます。未対応のAWS設定は有効にできません。")}</Alert>{fields}</SpaceBetween></Container></Form></form></ContentLayout>:service==='ssm'&&detail?<ContentLayout header={<Header variant="h1" actions={<SpaceBetween direction="horizontal" size="xs"><Button iconName="refresh" ariaLabel={t('Refresh parameter','パラメータを更新')} onClick={load}/><Button disabled={saving||busy} onClick={editParameter}>{t('Edit parameter','パラメータを編集')}</Button><Button onClick={()=>open('delete',{name:detail.Name})}>{t('Delete parameter','パラメータを削除')}</Button></SpaceBetween>}>{identifier(detail.Name)}</Header>}><SpaceBetween size="l">{error&&<Alert type="error">{error}</Alert>}{message&&<Alert type="success" dismissible onDismiss={()=>setMessage('')}>{notice(message)}</Alert>}<Alert type="info">{t("Independent local simulation. Standard text parameters only.","独立したローカルシミュレーションです。Standardのテキストパラメータのみ対応しています。")}</Alert><Tabs activeTabId="overview" tabs={[{id:'overview',label:t('Overview','概要')},{id:'history',label:t('History','履歴'),disabled:true},{id:'tags',label:t('Tags','タグ'),disabled:true}]}/><Container header={<Header variant="h2">{t('Parameter details','パラメータの詳細')}</Header>}><SpaceBetween size="l"><KeyValuePairs columns={2} minColumnWidth={280} items={[{label:t('Name','名前'),value:identifier(detail.Name)},{label:'ARN',value:identifier(detail.ARN)},{label:t('Type','タイプ'),value:detail.Type},{label:t('Version','バージョン'),value:detail.Version},{label:t('Tier','階層'),value:'Standard'},{label:t('Data type','データ型'),value:detail.DataType}]}/>{detail.Type==='SecureString'?<SecureParameterValue key={JSON.stringify([detail.Name,detail.Version,region,principal,generation.current])} decrypt={decryptParameter}/>:<FormField label={t('Value','値')}><Textarea readOnly rows={4} value={detail.Value}/></FormField>}</SpaceBetween></Container></SpaceBetween></ContentLayout>:<SpaceBetween size="l">
        {service!=='cfn'&&<Alert type="info" header={t('Local simulation','ローカルシミュレーション')}>{persistent?t("Your resources survive restart.","リソースは再起動後も保持されます。"):t("Your resources reset when the process stops.","プロセスが停止するとリソースがリセットされます。")} {t('This is an independent simulator, not the AWS console.','AWSコンソールとは異なる独立したシミュレーターです。')}</Alert>}
        {error&&items.length>0&&<Alert type="error">{error}</Alert>}
        {message&&<Alert type="success" dismissible onDismiss={()=>setMessage('')}>{notice(message)}</Alert>}
        {service==='ssm'&&<><Header variant="h1">Parameter Store</Header><Tabs activeTabId="mine" tabs={[{id:'mine',label:t('My parameters','マイパラメータ')},{id:'public',label:t('Public parameters (not implemented)','パブリックパラメータ（未対応）'),disabled:true},{id:'settings',label:t('Settings (not implemented)','設定（未対応）'),disabled:true}]}/>{capabilities?.consoleScope?<Alert type="info">{t('Only the parameter assigned to this session is listed. Open its name to read its value. Metadata is not fetched until you open it.','このセッションに割り当てられたパラメータだけを表示しています。名前を開くと値を読み取れます。詳細情報は開くまで取得しません。')}</Alert>:error&&<Container header={<Header variant="h2">{t('Open a parameter by name','名前を指定してパラメータを開く')}</Header>}><Form actions={<Button onClick={()=>inspect({name:form.lookup||''})}>{t('Open parameter','パラメータを開く')}</Button>}><FormField label={t('Parameter name','パラメータ名')} description={t('Use a direct name when your identity cannot list parameters.','演習IDに一覧表示権限がない場合は、名前を直接指定してください。')}><Input value={form.lookup||''} placeholder="/team/hello" onChange={({detail})=>change('lookup',detail.value)}/></FormField></Form></Container>}</>}
        {bucket&&<><Header variant="h1">{identifier(bucket)}</Header><Tabs tabs={[{id:'objects',label:t('Objects','オブジェクト')},{id:'properties',label:t('Properties','プロパティ')},{id:'permissions',label:t('Permissions','アクセス許可')},{id:'metrics',label:t('Metrics','メトリクス'),disabled:true},{id:'management',label:t('Management','管理')}]} activeTabId={bucketTab} onChange={({detail})=>{if(saving)return;setBucketTab(detail.activeTabId);dismissResourceForm()}}/></>}
        {bucket&&bucketTab==='management'?<S3Multipart key={bucket+principal+region+navigationVersion} bucket={bucket} region={region} request={s3Request} onSaving={setSaving} onComplete={load}/>:bucket&&bucketTab!=='objects'?<S3Settings key={bucket+principal+bucketTab} bucket={bucket} tab={bucketTab} request={s3Request} onSaving={setSaving}/>:<>
        <SelectableTable label={t("Resource selection","リソースの選択")} rowName={item=>t('Select ','選択 ')+item.name}
          variant="full-page" stickyHeader loading={busy} loadingText={t('Loading resources','リソースを読み込み中')} trackBy={showVersions&&bucket?"id":"name"} selectedItems={selected} onSelectionChange={({detail})=>setSelected(detail.selectedItems)} ariaLabels={{tableLabel:title}} columnDefinitions={columns} items={filtered.slice((page-1)*10,page*10)} sortingColumn={sort} sortingDescending={descending} onSortingChange={({detail})=>{setSort(detail.sortingColumn);setDescending(detail.isDescending);setSelected([])}}
          header={<Header variant="awsui-h1-sticky" counter={counted?'('+items.length+')':undefined} description={bucket?t("Objects are identified by their complete key. The console and SDK share the same state.","オブジェクトは完全なキーで識別されます。コンソールとSDKは同じ状態を使用します。"):service==='ssm'?t("Store and read text settings through the same SSM API as SDK clients.","SDKと同じSSM APIを使用してテキスト設定を保存・取得します。"):service==='cfn'?t("Only the documented CloudFormation resource types are supported. Stack updates and change sets are not implemented.","ドキュメントに記載されたCloudFormationリソースのみ対応しています。更新と変更セットは未対応です。"):t("Create buckets and organize your local objects.","バケットを作成し、ローカルのオブジェクトを整理します。")} actions={<SpaceBetween direction="horizontal" size="xs"><Button iconName="refresh" ariaLabel={t('Refresh resources','リソースを更新')} onClick={load}/><Button disabled={!selected.length} onClick={()=>open('delete',{...selected[0]})}>{t('Delete','削除')}</Button>{service==='cfn'?<Button variant="primary" disabled={saving} onClick={()=>open('create-stack')}>{t('Create stack','スタックを作成')}</Button>:<Button variant="primary" onClick={primary}>{primaryText}</Button>}</SpaceBetween>}>{title}</Header>}
          filter={<SpaceBetween direction="horizontal" size="s">{bucket&&<Toggle checked={showVersions} onChange={({detail})=>{resetNativeList();setShowVersions(detail.checked);setSelected([])}}>{t('Show versions','バージョンを表示')}</Toggle>}<TextFilter filteringText={filter} filteringPlaceholder={bucket?t("Find objects by key","キーでオブジェクトを検索"):t("Find resources by name","名前でリソースを検索")} filteringAriaLabel={t('Find resources','リソースを検索')} onChange={({detail})=>{setFilter(detail.filteringText);setPage(1);setSelected([])}} countText={counted?filtered.length+t(filtered.length===1?' match':' matches','件一致'):''}/></SpaceBetween>}
          pagination={<Pagination currentPageIndex={page} pagesCount={Math.max(1,Math.ceil(filtered.length/10))} onChange={({detail})=>{setPage(detail.currentPageIndex);setSelected([])}} ariaLabels={{nextPageLabel:t("Next page","次のページ"),previousPageLabel:t("Previous page","前のページ"),pageLabel:n=>t('Page ','ページ ')+n}}/>}
          empty={<Box textAlign="center" margin={{vertical:'l'}}><SpaceBetween size="m">{error?<Alert type="error" header={t('Could not load resources','リソースを読み込めませんでした')}>{error}</Alert>:<><Box variant="h2">{filter?t('No matching resources','一致するリソースはありません'):bucket?t('This bucket is empty','このバケットは空です'):service==='ssm'?t('No parameters yet','パラメータはありません'):service==='cfn'?t('No stacks yet','スタックはありません'):t('No buckets yet','バケットはありません')}</Box><Box>{filter?t("Clear your filter to see resources.","フィルターを解除するとリソースが表示されます。"):t("Create a resource or use an SDK client.","リソースを作成するか、SDKを使用してください。")}</Box>{filter?<Button onClick={()=>setFilter('')}>{t('Clear filter','フィルターをクリア')}</Button>:service!=='cfn'&&<Button onClick={primary}>{primaryText}</Button>}</>}</SpaceBetween></Box>}/>
        </>}
        {service==='cfn'&&detail&&<CloudFormationDetails key={JSON.stringify([detail.stackName,detail.revision,region,principal,navigationVersion])} stackName={detail.stackName} region={region} request={request} onDismiss={()=>setDetail(null)}/>}
        {service==='cfn'&&<CloudFormationLookup key={JSON.stringify([principal,region])} onOpen={openStackHistory}/>}
        <Box color="text-body-secondary" fontSize="body-s">{principal} · {region} · {persistent?t('Persistent environment','永続環境'):t('Temporary environment','一時環境')} · {t('No external cloud connection','外部クラウド接続なし')}</Box>
      </SpaceBetween>;
  const emulatorContent=emulatorView&&<EmulatorResources key={JSON.stringify([emulatorView.service,region,navigationVersion])}
    view={emulatorView} label={label} region={region} request={request}/>;
  const awsContent=emulatorContent||nativeContent;
  return <>
    {provider==='rosa'?(ready&&serviceAvailable(service,capabilities)?<ROSAView key={JSON.stringify([principal,navigationVersion])} request={request} scope={capabilities.rosa} controls={controls}/>:<>{controls}{unavailable}</>):provider==='vmware'?(ready&&serviceAvailable(service,capabilities)?<VMwareCloudView key={'vmware:'+principal} request={request} scope={capabilities.vmwareCloud} controls={controls}/>:<>{controls}{unavailable}</>):provider==='sakura'?<SakuraConsole controls={controls} configuration={service==='sakura-servers'?sakuraServerScope:sakuraScope} service={service} canOpenNetwork={ready&&serviceAvailable('sakura-network',capabilities)} canOpenObjectStorage={ready&&serviceAvailable('sakura-object-storage',capabilities)} canOpenAppRun={ready&&serviceAvailable('sakura-apprun',capabilities)} canOpenServers={ready&&serviceAvailable('sakura-servers',capabilities)} canOpenDisks={ready&&serviceAvailable('sakura-disks',capabilities)} onServiceChange={navigate}>{ready&&serviceAvailable(service,capabilities)?(service==='sakura-network'?<SakuraNetwork key={JSON.stringify([principal,navigationVersion,capabilities.sakuraNetwork.endpoint])} request={request} endpoint={capabilities.sakuraNetwork.endpoint}/>:service==='sakura-object-storage'?<SakuraObjectStorage key={sakuraContext} request={request}/>:service==='sakura-apprun'?<SakuraAppRun key={sakuraContext} request={request}/>:service==='sakura-servers'?<SakuraServers key={sakuraServerContext} request={request} capability={sakuraServerScope} contextKey={sakuraServerContext}/>:<SakuraDisks key={sakuraContext} request={request} configuration={sakuraScope} contextKey={sakuraContext}/>):unavailable}</SakuraConsole>:provider==='gcp'&&service==='gcp-catalog'?<GCPConsoleShell controls={controls} product={t('Service catalog','サービスカタログ')} resource={t('Google APIs','Google API')}>{ready&&serviceAvailable(service,capabilities)?<GCPCatalogView key={'gcp-catalog:'+principal} request={request} catalog={capabilities?.gcpCatalog}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-appengine'?<GCPConsoleShell controls={controls} product="App Engine" resource={t('Dashboard','ダッシュボード')}>{ready&&serviceAvailable(service,capabilities)?<GCPAppEngineView key={'gcp-appengine:'+principal} request={request} appEngine={capabilities?.gcpAppEngine}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-telco-automation'?<GCPConsoleShell controls={controls} product="Telecom Network Automation" resource={t('Blueprints','ブループリント')} resourceNavigable>{ready&&serviceAvailable(service,capabilities)?<TelcoAutomation key={JSON.stringify([principal,capabilities.gcpTelcoAutomation.project])} scope={capabilities.gcpTelcoAutomation} request={request}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-license-manager'?<GCPConsoleShell controls={controls} product="License Manager" resource={t('License configurations','ライセンス構成')}>{ready&&serviceAvailable(service,capabilities)?<LicenseManager key={JSON.stringify([principal,capabilities.gcpLicenseManager.project])} scope={capabilities.gcpLicenseManager} request={request}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-firebase-storage'?<GCPConsoleShell controls={controls} product="Cloud Storage for Firebase" resource={t('Linked buckets','リンク済みのバケット')}>{ready&&serviceAvailable(service,capabilities)?<FirebaseStorageView key={principal} request={request} scope={capabilities.gcpFirebaseStorage}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-error-reporting'?<GCPConsoleShell key={JSON.stringify([principal,capabilities?.gcpErrorReporting?.project])} controls={controls} product="Error Reporting" resource={t('Error groups','エラーグループ')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<ErrorReportingView request={request} scope={capabilities.gcpErrorReporting}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-profiler'?<GCPConsoleShell key={JSON.stringify([principal,capabilities?.gcpProfiler?.project])} controls={controls} product="Profiler" resource={t('Profiles','プロファイル')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPProfilerView request={request} capability={capabilities.gcpProfiler}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-trace'?<GCPConsoleShell key={traceContext} controls={controls} product="Trace" resource={t('Trace explorer','トレース エクスプローラ')} resourceNavigable resourceDisabled={!traceScope}>{traceScope?<GCPTraceView key={traceContext} request={request} capability={traceScope}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-bigquery'?<GCPConsoleShell controls={controls} product="BigQuery" resource={t('Studio','スタジオ')}>{ready&&serviceAvailable(service,capabilities)?<GCPBigQueryView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpBigQuery.project])} request={request} capability={capabilities.gcpBigQuery}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-batch'?<GCPConsoleShell controls={controls} product="Batch" resource={t('Jobs','ジョブ')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPBatchView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpBatch.project])} request={request} capability={capabilities.gcpBatch}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-media-cdn'?<GCPConsoleShell controls={controls} product="Media CDN" resource={t('Services','サービス')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPMediaCDNView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpMediaCDN.project])} request={request} invoke={invokeRequest} capability={capabilities.gcpMediaCDN}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&isMessaging(service)?<GCPConsoleShell controls={controls} product={serviceDescriptor(service).label} resource={service==='gcp-pubsub'?t('Topics and subscriptions','トピックとサブスクリプション'):service==='gcp-cloud-tasks'?t('Queues','キュー'):t('Jobs','ジョブ')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPMessagingView key={JSON.stringify([service,principal,dnsEpoch])} request={request} scope={messagingScope(service,capabilities)} service={service}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-dataflow'?<GCPConsoleShell controls={controls} product="Dataflow" resource={t('Jobs','ジョブ')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPDataflowView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpDataflow.project])} request={request} capability={capabilities.gcpDataflow}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-earth-engine'?<GCPConsoleShell controls={controls} product="Earth Engine" resource={t('Assets','アセット')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPEarthEngineView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpEarthEngine.project])} request={request} capability={capabilities.gcpEarthEngine}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-cloudsql'?<GCPConsoleShell controls={controls} product="Cloud SQL" resource={t('Instances','インスタンス')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPCloudSQLView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpCloudSQL.project])} request={request} capability={capabilities.gcpCloudSQL}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-bigtable'?<GCPConsoleShell controls={controls} product="Bigtable" resource={t('Instances','インスタンス')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPBigtableView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpBigtable.project])} request={request} capability={capabilities.gcpBigtable}/>:unavailable}</GCPConsoleShell>:provider==='gcp'&&service==='gcp-dns'?<GCPConsoleShell controls={controls} product="Cloud DNS" resource={t('Zones','ゾーン')} resourceNavigable resourceDisabled={!ready||!serviceAvailable(service,capabilities)}>{ready&&serviceAvailable(service,capabilities)?<GCPDNSView key={JSON.stringify([principal,dnsEpoch,capabilities.gcpDns.project])} request={request} project={capabilities.gcpDns.project} canEditSRV={capabilities.gcpDns.operations.includes('changes.create')} canReadHistory={capabilities.gcpDns.operations.includes('changes.list')}/>:unavailable}</GCPConsoleShell>:provider==='gcp'?<GCPConsoleShell controls={controls}>{ready&&serviceAvailable(service,capabilities)?<GCPStorageView key={'gcp:'+principal+':'+cloudStorage.gcp?.project} request={request} project={cloudStorage.gcp?.project}/>:unavailable}</GCPConsoleShell>:provider==='azure'?<AzureConsoleShell controls={controls}>{ready&&serviceAvailable(service,capabilities)?(service==='azure-queue'?<AzureQueueView key={JSON.stringify(['azure-queue',principal,navigationVersion,capabilities.azureQueue.account])} request={request} account={capabilities.azureQueue.account} principal={queueReferenceSelection(principal,identitySelection,dnsEpoch)}/>:service==='azure-arm'?<AzureARMView key={'azure-arm:'+principal} request={request} catalog={capabilities?.azureCatalog}/>:<AzureBlobView key={'azure:'+principal+':'+cloudStorage.azure?.account} request={request} account={cloudStorage.azure?.account}/>):unavailable}</AzureConsoleShell>:<>{controls}
    <AppLayout ariaLabels={{navigation:t("Service navigation","サービスナビゲーション"),navigationToggle:t("Toggle service navigation","サービスナビゲーションを切り替え"),navigationClose:t("Close service navigation","サービスナビゲーションを閉じる"),tools:t("Help panel","ヘルプパネル"),toolsToggle:t("Toggle help panel","ヘルプパネルを切り替え"),toolsClose:t("Close help panel","ヘルプパネルを閉じる")}} headerSelector="#navigation" contentType={pageForm?"form":service==='home'?"default":"table"} navigationHide={service==='home'||service==='cloudshell'||(amplifyPage&&!amplifyHref)} navigationOpen={navOpen} onNavigationChange={({detail})=>setNavOpen(detail.open)} toolsOpen={toolsOpen} onToolsChange={({detail})=>setToolsOpen(detail.open)} tools={<HelpPanel header={<Header variant="h2">{t('Simulator scope','シミュレーターの対応範囲')}</Header>}><SpaceBetween size="m"><p>{t("Independent local simulator. Not affiliated with AWS. No real cloud resources are created.","AWSとは無関係の独立したローカルシミュレーターです。実クラウドのリソースは作成されません。")}</p><p>{t("S3 basic operations, Standard SSM text parameters, Python 3.12 Lambda functions and only the documented CloudFormation resource types. Stack updates and change sets are not implemented.","S3の基本操作、StandardのSSMテキストパラメータ、Python 3.12のLambdaに対応しています。CloudFormationは記載されたリソースに限定され、更新と変更セットは未対応です。")}</p><p>{t("KMS supports bounded local symmetric keys, explicit IAM and simulator-only ciphertext; no real HSM or other-service encryption integration.","KMSは限定されたローカル対称キー、明示的IAM、専用の暗号文に対応します。実HSMや他サービスの暗号化連携はありません。")}</p><p>{t("Google Cloud Storage and Azure Blob Storage have bounded local owner-only scopes. Google IAM, Azure RBAC, federation and cloud account provisioning are not implemented.","Cloud StorageとBlob Storageはローカル所有者のみの限定スコープです。Google IAM、Azure RBAC、フェデレーション、クラウドアカウント作成は未対応です。")}</p><Button onClick={()=>open('policy',{principal:'reader',policy:defaultPolicy})}>{t('Manage identity policy','IDポリシーを管理')}</Button><Link href="/_simulator/licenses/CONSOLE-NOTICES.txt">{t('Console licenses','コンソールのライセンス')}</Link></SpaceBetween></HelpPanel>}
      navigation={<SideNavigation header={{text:label,href:amplifyHref||kinesisHref||ssmSections[0]?.href||(inCloudWatch?cloudWatchParent:null)||'#'}} activeHref={amplifyPage?amplifyHref:service==='kinesis'?kinesisHref:service==='vpc'?vpcConsoleHref(region,vpcRoute?.section||'vpcs'):isSystemsManagerRoute(service)?ssmActive?.href:service==='imagebuilder'?imageBuilderDefinitionsHref(region):service==='cloudtrail'?cloudTrailTrailsHref(region):cloudWatchActive?.href||'#/'+service} onFollow={e=>{e.preventDefault();const v=e.detail.href;if(vpcConsoleRoute(v)){followVpc(v)}else if(v==='#/policy'){open('policy',{principal:'reader',policy:defaultPolicy})}else navigate(v==='#'?service:serviceFromHash(v))}} items={[...(amplifyPage?(amplifyHref?[{type:'link',text:amplifyApplications,href:amplifyHref}]:[]):service==='kinesis'?(kinesisHref?[{type:'link',text:t('Data streams','データストリーム'),href:kinesisHref}]:[]):service==='ec2'?[{type:'link',text:t('Instances','インスタンス'),href:'#/ec2'}]:service==='vpc'?vpcNav():service==='s3'?[{type:'link',text:t('General purpose buckets','汎用バケット'),href:'#/s3'}]:isSystemsManagerRoute(service)?ssmSections.map(({href,en,ja})=>({type:'link',text:t(en,ja),href})):service==='lambda'?[{type:'link',text:t('Functions','関数'),href:'#/lambda'}]:service==='iam'?[{type:'link',text:t('Roles','ロール'),href:'#/iam'}]:service==='kms'?[{type:'link',text:t('Customer managed keys','カスタマー管理キー'),href:'#/kms'}]:service==='apigateway'?[{type:'link',text:t('APIs','API'),href:'#/apigateway'}]:service==='wafv2'?[{type:'link',text:t('Web ACLs','ウェブACL'),href:'#/wafv2'}]:service==='dynamodb'?[{type:'link',text:t('Tables','テーブル'),href:'#/dynamodb'}]:service==='connect-health-appointments'?[{type:'link',text:t('Appointment practice','予約の練習'),href:'#/connect-health-appointments'}]:service==='connect-decisions'?[{type:'link',text:t('Shortage insights','在庫不足のインサイト'),href:'#/connect-decisions'}]:service==='repostspace-member'?[{type:'link',text:t('Channel questions','チャンネルの質問'),href:'#/repostspace-member'}]:service==='codecatalyst'?[{type:'link',text:t('Projects','プロジェクト'),href:'#/codecatalyst'}]:service==='claude-platform'?[{type:'link',text:t('Workspaces','ワークスペース'),href:'#/claude-platform'}]:service==='support'?[{type:'link',text:t('Support cases','サポートケース'),href:'#/support'}]:service==='cognito-idp'?[{type:'link',text:emulatorView?t(...emulatorView.title):t('Application user','アプリの利用者'),href:'#/cognito-idp'}]:service==='simpledb'?[{type:'link',text:t('Domains','ドメイン'),href:'#/simpledb'}]:service==='cloudfront'?[{type:'link',text:t('Distributions','ディストリビューション'),href:'#/cloudfront'}]:service==='codestar-notifications'?[{type:'link',text:t('Notification rules','通知ルール'),href:'#/codestar-notifications'}]:service==='autoscaling-plans'?[{type:'link',text:t('Scaling plans','スケーリングプラン'),href:'#/autoscaling-plans'}]:service==='route53'?[{type:'link',text:t('Hosted zones','ホストゾーン'),href:'#/route53'}]:service==='sqs'?[{type:'link',text:t('Queues','キュー'),href:'#/sqs'}]:service==='sns'?[{type:'link',text:t('Subscriptions','サブスクリプション'),href:'#/sns'}]:service==='imagebuilder'?(imageBuilderCurrent?[{type:'link',text:t('Saved definitions','保存済みの設定'),href:imageBuilderDefinitionsHref(region)}]:[]):service==='cloudtrail'?(trailCurrent?[{type:'link',text:trailHistoryOnly?t('Event history','イベント履歴'):t('Trails','証跡'),href:cloudTrailTrailsHref(region)}]:[]):inCloudWatch?cloudWatchNav():service==='secretsmanager'?[{type:'link',text:t('Secrets','シークレット'),href:'#/secretsmanager'}]:[{type:'link',text:t('Stacks','スタック'),href:'#/cfn'}]),...(identitySelection&&service!=='route53'?[{type:'divider'},{type:'section',text:t('Simulator controls','シミュレーターの操作'),items:[{type:'link',text:t('Identity policies','IDポリシー'),href:'#/policy'}]}]:[])]}/>} breadcrumbs={<BreadcrumbGroup items={amplifyPage?amplifyBreadcrumbs():service==='vpc'?vpcBreadcrumbs():isSystemsManagerRoute(service)?ssmBreadcrumbs():inCloudWatch?cloudWatchBreadcrumbs():service==='home'?[]:[{text:t('Console Home','コンソールのホーム'),href:'#/home'},{text:label,href:service==='kinesis'?(kinesisHref||'#'):service==='imagebuilder'?(imageBuilderDefinitionsHref(region)||'#'):service==='cloudtrail'?(cloudTrailTrailsHref(region)||'#'):'#/'+service},...(bucket?[{text:bucket,href:'#/s3'}]:[])]} onFollow={e=>{e.preventDefault();const href=e.detail.href;if(vpcConsoleRoute(href))followVpc(href);else if(amplifyPage){if(href==='#/home')navigate('home');else if(amplifyHref&&href===amplifyHref)navigate('amplify')}else if(service==='kinesis'){const target=serviceFromHash(href);if(target)navigate(target)}else if(isSystemsManagerRoute(service)||inCloudWatch){if(!followLogs(href)&&href!==location.hash)navigate(serviceFromHash(href))}else navigate(href.slice(2))}} ariaLabel={t('Breadcrumbs','パンくずリスト')}/>}
      content={!ready?<StatusIndicator type="loading">{t('Loading service capabilities','サービスの対応状況を読み込み中')}</StatusIndicator>:(amplifyCurrent||kinesisCurrent||imageBuilderCurrent||trailCurrent||appConfigCurrent||aiOpsCurrent||emulatorView||serviceAvailable(service,capabilities))?awsContent:unavailable}
    />
    </>}
    {!pageForm&&modal!=='create-stack'&&<Modal visible={!!modal} onDismiss={()=>!saving&&close()} header={modalTitle} closeAriaLabel={t('Close dialog','ダイアログを閉じる')} footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs"><Button disabled={saving} onClick={close}>{t('Cancel','キャンセル')}</Button><Button variant="primary" loading={saving} onClick={submit}>{modal==='delete'?(bucket&&!form.versionId?t('Delete object','オブジェクトを削除'):t('Delete permanently','完全に削除')):modal==='object'?t('Download object','オブジェクトをダウンロード'):modal==='identity'?t('Choose identity','演習IDを選択'):modal==='policy'?t('Save policy','ポリシーを保存'):modal==='parameter'?(form.overwrite?t('Save changes','変更を保存'):t('Create parameter','パラメータを作成')):primaryText}</Button></SpaceBetween></Box>}><Form errorText={modalError}>{fields}</Form></Modal>}
  </>;
}
// The existing standalone build still mounts on its original routes.
if (typeof TENKA_CONSOLE_EMBED_ONLY === 'undefined') {
  createRoot(document.getElementById('root')).render(<LocaleProvider>{location.pathname==='/_simulator/login'?<Login/>:location.hash==='#/terminal'?<SSMTerminal/>:<Console/>}</LocaleProvider>);
}
