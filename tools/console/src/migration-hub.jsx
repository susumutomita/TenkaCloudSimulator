import React,{useEffect,useMemo,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';

const services={mgh:'AWSMigrationHub',discovery:'AWSPoseidonService_V2015_11_01'};
const appStatuses=['NOT_STARTED','IN_PROGRESS','COMPLETED'];
const taskStatuses=['NOT_STARTED','IN_PROGRESS','FAILED','COMPLETED'];
const taskKey=task=>JSON.stringify([task.ProgressUpdateStream,task.MigrationTaskName]);

function client(request,region,signal) {
  return async (service,op,body={})=>{
    const response=await request('/',{method:'POST',signal,redirect:'error',headers:{
      'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':region,'X-Amz-Target':services[service]+'.'+op,
    },body:JSON.stringify(body)});
    const result=JSON.parse((await response.text())||'{}');
    if(!response.ok)throw Error(result.message||result.__type||String(response.status));
    return result;
  };
}

async function pages(call,service,op,field,input={}) {
  const tokenKey=service==='mgh'?'NextToken':'nextToken';
  const records=[],seen=new Set();let token;
  do {
    const result=await call(service,op,{...input,...(token&&{[tokenKey]:token})});
    const page=result[field];token=result[tokenKey];
    if(!Array.isArray(page)||records.length+page.length>32000||token&&(!page.length||typeof token!=='string'||seen.has(token)))throw Error('Unexpected inventory page.');
    records.push(...page);if(token)seen.add(token);
  } while(token);
  return records;
}

function useSnapshot(read,keys) {
  const owner=useMemo(()=>({}),keys);
  const empty={loading:true,rows:null,error:''};
  const [result,setResult]=useState(empty);
  useEffect(()=>{
    const controller=new AbortController();
    setResult({owner,loading:true,rows:null,error:''});
    read(controller.signal).then(rows=>{if(!controller.signal.aborted)setResult({owner,loading:false,rows,error:''})})
      .catch(error=>{if(!controller.signal.aborted)setResult({owner,loading:false,rows:null,error:error.message})});
    return ()=>controller.abort();
  },[owner]);
  return result.owner===owner?result:empty;
}
function pick(label,options,value,change,disabled,placeholder) {
  return <FormField label={label}><Select selectedOption={options.find(item=>item.value===value)||null}
    options={options} disabled={disabled} placeholder={placeholder} onChange={e=>change(e.detail.selectedOption.value)}/></FormField>;
}

// The servers that an agent found. Only DescribeConfigurations returns their
// addresses, for up to 100 servers a call.
export async function collectedServers(call) {
  const ids=(await pages(call,'discovery','ListConfigurations','configurations',{configurationType:'SERVER'}))
    .filter(row=>row['server.agentId']).map(row=>row['server.configurationId']);
  const servers=[];
  while(ids.length){
    const {configurations}=await call('discovery','DescribeConfigurations',{configurationIds:ids.splice(0,100)});
    servers.push(...configurations.map(row=>({id:row['server.configurationId'],name:row['server.hostName'],agent:row['server.agentId'],
      addresses:JSON.parse(row['server.networkInterfaceInfo']).map(network=>network.ipAddress).join(', ')})));
  }
  return servers;
}

function DiscoveryAgents({request,region,revision,busy,mutate,refresh,t}) {
  const agents=useSnapshot(signal=>pages(client(request,region,signal),'discovery','DescribeAgents','agentsInfo'),[request,region,revision]);
  const servers=useSnapshot(signal=>collectedServers(client(request,region,signal)),[request,region,revision]);
  const error=agents.error||servers.error;
  const instruct=(op,agent)=>mutate(async call=>{
    const {agentsConfigurationStatus:[result]}=await call('discovery',op,{agentIds:[agent.agentId]});
    if(!result.operationSucceeded)throw Error(t('The agent no longer exists: ','エージェントはもう存在しません: ')+agent.agentId);
  });
  const action=agent=>{
    const [op,label]=agent.collectionStatus.startsWith('START')?['StopDataCollectionByAgentIds',t('Stop collection','採取を停止')]:['StartDataCollectionByAgentIds',t('Start collection','採取を開始')];
    return <Button disabled={busy||agents.loading} ariaLabel={label+' '+agent.agentId} onClick={()=>instruct(op,agent)}>{label}</Button>;
  };
  return <Container header={<Header variant="h2" description={t('An instruction takes effect when the agent receives it. Refresh to see the result.','指示はエージェントが受け取ると有効になります。更新して結果を確認してください。')}
    actions={<Button iconName="refresh" ariaLabel={t('Refresh agents','エージェントを更新')} disabled={busy||agents.loading||servers.loading} onClick={refresh}/>}>{t('Agents and collected servers','エージェントと採取済みサーバー')}</Header>}>
    <SpaceBetween size="m">{error&&<Alert type="error">{error}</Alert>}
      <Table variant="embedded" wrapLines loading={agents.loading} items={agents.rows||[]} trackBy="agentId" header={<Header variant="h3">{t('Agents','エージェント')}</Header>} empty={t('No agents','エージェントはありません')}
        columnDefinitions={[{id:'id',header:t('Agent ID','エージェント ID'),minWidth:180,isRowHeader:true,cell:agent=>agent.agentId},{id:'host',header:t('Host name','ホスト名'),minWidth:180,cell:agent=>agent.hostName},
          {id:'health',header:t('Health','正常性'),cell:agent=>agent.health},{id:'collection',header:t('Collection status','採取の状態'),cell:agent=>agent.collectionStatus},
          {id:'ping',header:t('Last heartbeat','最終ハートビート'),minWidth:180,cell:agent=>agent.lastHealthPingTime},{id:'action',header:t('Actions','操作'),minWidth:160,cell:action}]}/>
      <Table variant="embedded" wrapLines loading={servers.loading} items={servers.rows||[]} trackBy="id" header={<Header variant="h3">{t('Collected servers','採取済みサーバー')}</Header>} empty={t('No collected servers','採取済みサーバーはありません')}
        columnDefinitions={[{id:'name',header:t('Server name','サーバー名'),minWidth:180,isRowHeader:true,cell:server=>server.name},{id:'addresses',header:t('Addresses','アドレス'),minWidth:140,cell:server=>server.addresses},
          {id:'agent',header:t('Source agent','採取元エージェント'),minWidth:180,cell:server=>server.agent}]}/>
    </SpaceBetween>
  </Container>;
}

export default function MigrationHub({request,region,discovery,write,t}) {
  const [revision,setRevision]=useState(0),[error,setError]=useState(''),[busy,setBusy]=useState(false);
  const [importName,setImportName]=useState(''),[uri,setURI]=useState(''),[remove,setRemove]=useState(null);
  const [appID,setAppID]=useState(''),[serverID,setServerID]=useState(''),[taskID,setTaskID]=useState('');
  const [appStatus,setAppStatus]=useState('IN_PROGRESS'),[taskStatus,setTaskStatus]=useState('IN_PROGRESS'),[percent,setPercent]=useState('');
  const pending=useRef(null);
  useEffect(()=>()=>pending.current?.abort(),[]);
  const inventory=useSnapshot(async signal=>{
    if(region!=='us-east-1')return null;
    const call=client(request,region,signal);
    if(discovery) return {imports:await pages(call,'discovery','DescribeImportTasks','tasks')};
    const [apps,servers,states,tasks]=await Promise.all([
      pages(call,'discovery','ListConfigurations','configurations',{configurationType:'APPLICATION'}),
      pages(call,'discovery','ListConfigurations','configurations',{configurationType:'SERVER'}),
      pages(call,'mgh','ListApplicationStates','ApplicationStateList'),pages(call,'mgh','ListMigrationTasks','MigrationTaskSummaryList')
    ]);
    return {apps,servers,states,tasks};
  },[region,request,discovery,revision]);
  const rows=inventory.rows;
  const task=rows?.tasks?.find(row=>taskKey(row)===taskID);
  const parent=task&&{ProgressUpdateStream:task.ProgressUpdateStream,MigrationTaskName:task.MigrationTaskName};
  const details=useSnapshot(async signal=>{
    if(!task)return null;
    const call=client(request,region,signal);
    const [resources,updates]=await Promise.all([pages(call,'mgh','ListDiscoveredResources','DiscoveredResourceList',parent),
      pages(call,'mgh','ListMigrationTaskUpdates','MigrationTaskUpdateList',parent)]);
    return {resources,updates};
  },[task,request,region]);
  async function mutate(fn) {
    if(pending.current)return;
    const release=write();if(!release)return;
    const controller=new AbortController();pending.current=controller;setBusy(true);setError('');
    try{await fn(client(request,region,controller.signal));}
    catch(error){if(!controller.signal.aborted)setError(error.message);}
    finally{if(pending.current===controller){pending.current=null;if(!controller.signal.aborted){setBusy(false);setRemove(null);setRevision(r=>r+1)}}release();}
  }
  if(region!=='us-east-1')return <Alert>{t('The local Migration Hub inventory is available in us-east-1.','ローカル移行インベントリは us-east-1 で利用できます。')}</Alert>;
  const locked=busy||inventory.loading||!rows;
  const refresh=<Button iconName="refresh" ariaLabel={t('Refresh migration inventory','移行インベントリを更新')} disabled={busy||inventory.loading} onClick={()=>setRevision(r=>r+1)}/>;
  const alert=(error||inventory.error||details.error)&&<Alert type="error">{error||inventory.error||details.error}</Alert>;
  if(discovery)return <SpaceBetween size="m">{alert}<Container header={<Header variant="h2" actions={refresh}>{t('Inventory imports','インベントリ取込')}</Header>}>
    <SpaceBetween size="m">
      <ColumnLayout columns={2}><FormField label={t('Import name','取込名')}><Input disabled={busy} value={importName} onChange={e=>setImportName(e.detail.value)}/></FormField>
      <FormField label={t('S3 CSV URL','S3 CSV URL')}><Input disabled={busy} value={uri} placeholder="s3://bucket/servers.csv" onChange={e=>setURI(e.detail.value)}/></FormField></ColumnLayout>
      <Button disabled={locked||!importName||!uri} onClick={()=>mutate(call=>call('discovery','StartImportTask',{name:importName,importUrl:uri,clientRequestToken:crypto.randomUUID()}))}>{t('Import inventory','インベントリを取り込む')}</Button>
      <Table loading={inventory.loading} items={rows?.imports||[]} trackBy="importTaskId" empty={t('No inventory imports','取込はありません')}
        columnDefinitions={[{id:'name',header:t('Import name','取込名'),cell:item=>item.name},{id:'status',header:t('Status','状態'),cell:item=>item.status},
          {id:'counts',header:t('Servers / applications','サーバー数 / アプリ数'),cell:item=>item.serverImportSuccess+' / '+item.applicationImportSuccess},
          {id:'delete',header:t('Actions','操作'),cell:item=><Button disabled={busy} onClick={()=>setRemove(item)}>{t('Delete import data','取込データを削除')}</Button>}]}/>
      {remove&&<Modal visible header={t('Delete import data','取込データを削除')} onDismiss={()=>{if(!busy)setRemove(null)}} footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy} onClick={()=>setRemove(null)}>{t('Cancel','キャンセル')}</Button><Button variant="primary" disabled={busy} onClick={()=>mutate(call=>call('discovery','BatchDeleteImportData',{importTaskIds:[remove.importTaskId],deleteHistory:true}).then(out=>{if(out.errors?.length)throw Error(out.errors[0].errorDescription)}))}>{t('Delete','削除')}</Button></SpaceBetween></Box>}>
        {t('Delete the imported inventory and its migration associations for ','次の取込で作成したインベントリと移行の関連付けを削除します。')}{remove.name}
        <Box>{t('Servers that an agent also collected stay with their associations.','エージェントも採取したサーバーとその関連付けは残ります。')}</Box>
      </Modal>}
    </SpaceBetween>
  </Container>
  <DiscoveryAgents request={request} region={region} revision={revision} busy={busy} mutate={mutate} refresh={()=>setRevision(r=>r+1)} t={t}/></SpaceBetween>;
  const app=rows?.apps?.find(row=>row['application.configurationId']===appID);
  const server=rows?.servers?.find(row=>row['server.configurationId']===serverID);
  const state=rows?.states?.find(row=>row.ApplicationId===appID);
  const linked=details.rows?.resources.some(row=>row.ConfigurationId===serverID);
  const validPercent=/^(0|[1-9][0-9]?|100)$/.test(percent);
  const options=values=>values.map(value=>({value,label:value}));
  return <SpaceBetween size="m">{alert}
    <Container header={<Header variant="h2" actions={refresh}>{t('Application migration status','アプリケーションの移行状態')}</Header>}>
      <SpaceBetween size="m">{pick(t('Imported application','取込済みアプリケーション'),(rows?.apps||[]).map(row=>({value:row['application.configurationId'],label:row['application.name'],description:row['application.configurationId']})),appID,setAppID,locked,t('Select an application','アプリケーションを選択'))}
        {app&&state&&<Box>{state.ApplicationStatus}{state.LastUpdatedTime!==undefined&&' · '+new Date(state.LastUpdatedTime*1000).toISOString()}</Box>}
        {pick(t('Application status','アプリケーションの状態'),options(appStatuses),appStatus,setAppStatus,locked||!app)}
        <Button disabled={locked||!app} onClick={()=>mutate(call=>call('mgh','NotifyApplicationState',{ApplicationId:appID,Status:appStatus}))}>{t('Report application status','アプリケーションの状態を報告')}</Button>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2">{t('Migration task progress','移行タスクの進捗')}</Header>}>
      <SpaceBetween size="m">{pick(t('Migration task','移行タスク'),(rows?.tasks||[]).map(row=>({value:taskKey(row),label:row.MigrationTaskName,description:row.ProgressUpdateStream})),taskID,setTaskID,locked,t('Select a migration task','移行タスクを選択'))}
        <ColumnLayout columns={2}>{pick(t('Task status','タスクの状態'),options(taskStatuses),taskStatus,setTaskStatus,locked||!task)}
          <FormField label={t('Progress percent','進捗率')}><Input value={percent} disabled={locked||!task} type="number" onChange={e=>setPercent(e.detail.value)}/></FormField></ColumnLayout>
        <Button disabled={locked||!task||!validPercent} onClick={()=>mutate(call=>call('mgh','NotifyMigrationTaskState',{...parent,Task:{Status:taskStatus,ProgressPercent:Number(percent)},UpdateDateTime:Date.now()/1000,NextUpdateSeconds:60}))}>{t('Report task progress','タスクの進捗を報告')}</Button>
        {pick(t('Discovered server','検出済みサーバー'),(rows?.servers||[]).map(row=>({value:row['server.configurationId'],label:row['server.hostName'],description:row['server.configurationId']})),serverID,setServerID,locked||!task,t('Select a server','サーバーを選択'))}
        <Button disabled={locked||!task||!server||!details.rows} onClick={()=>mutate(call=>linked?call('mgh','DisassociateDiscoveredResource',{...parent,ConfigurationId:serverID}):call('mgh','AssociateDiscoveredResource',{...parent,DiscoveredResource:{ConfigurationId:serverID}}))}>
          {linked?t('Remove server association','サーバーの関連付けを解除'):t('Associate server','サーバーを関連付ける')}</Button>
        {task&&<Table loading={details.loading} items={details.rows?.updates||[]} trackBy="UpdateDateTime"
          header={<Header variant="h3">{t('Reported progress','報告済みの進捗')}</Header>} empty={t('No reported updates','進捗の報告はありません')}
          columnDefinitions={[{id:'stamp',header:t('Reported at','報告時刻'),cell:row=>new Date(row.UpdateDateTime*1000).toISOString()},
            {id:'status',header:t('Status','状態'),cell:row=>row.MigrationTaskState.Status},{id:'progress',header:t('Progress percent','進捗率'),cell:row=>row.MigrationTaskState.ProgressPercent??'—'}]}/>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
