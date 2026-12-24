import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {agentCoreCall,latestOnly,listAll,runtimeInput,runtimePath,updateInput,validContainerUri,validRole,validRuntimeName} from './agentcore-runtimes.mjs';

const t2 = (t, en, ja) => t ? t(en, ja) : en;

// RuntimeDetail shows one runtime's versions and endpoints. It is keyed by
// Region and runtime ID, so another selection mounts a new detail and its
// unmount aborts this one's requests; each section keeps its own error.
function RuntimeDetail({request, region, runtime, onChanged, onPending, t}) {
  const controllers = useRef(new Set());
  useEffect(() => () => {for (const c of controllers.current) c.abort();}, []);
  const [versions,setVersions] = useState([]);
  const [endpoints,setEndpoints] = useState([]);
  const [loading,setLoading] = useState(true);
  const [loadError,setLoadError] = useState('');
  const [writeError,setWriteError] = useState('');
  const [revision,setRevision] = useState(0);
  const [description,setDescription] = useState('');
  const [endpointName,setEndpointName] = useState('');
  const [endpointVersion,setEndpointVersion] = useState(null);
  const [busy,setBusy] = useState(false);
  const gate = useRef(latestOnly());
  useEffect(() => {
    const controller = new AbortController();
    controllers.current.add(controller);
    const current = gate.current.begin();
    setLoading(true); setLoadError('');
    Promise.all([
      listAll(request,region,runtimePath(runtime.agentRuntimeId,'versions/'),'agentRuntimes',controller.signal),
      listAll(request,region,runtimePath(runtime.agentRuntimeId,'runtime-endpoints/'),'runtimeEndpoints',controller.signal),
    ]).then(([v,e]) => {if (current() && !controller.signal.aborted) {setVersions(v); setEndpoints(e);}})
      .catch(e => {if (current() && !controller.signal.aborted) setLoadError(e.message);})
      .finally(() => {controllers.current.delete(controller); if (current() && !controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request,region,runtime.agentRuntimeId,revision]);

  async function write(method, path, body) {
    if (busy) return;
    const controller = new AbortController();
    controllers.current.add(controller);
    setBusy(true); onPending?.(true); setWriteError('');
    try {
      await agentCoreCall(request,region,method,path,body,controller.signal);
      if (!controller.signal.aborted) {setRevision(r => r+1); onChanged?.();}
    } catch (e) {
      if (!controller.signal.aborted) setWriteError(e.message);
    } finally {
      controllers.current.delete(controller);
      if (!controller.signal.aborted) setBusy(false);
      onPending?.(false);
    }
  }
  const latest = versions[0]?.agentRuntimeVersion;
  const versionOptions = versions.map(v => ({value:v.agentRuntimeVersion,label:'v'+v.agentRuntimeVersion+' ('+v.status+')'}));
  return <SpaceBetween size="m">
    <Container header={<Header variant="h3" actions={<Button iconName="refresh" ariaLabel={t2(t,'Refresh runtime','ランタイムを再読み込み')} disabled={loading} onClick={() => setRevision(r => r+1)}/>}>
      {runtime.agentRuntimeName}</Header>}>
      <SpaceBetween size="s">
        {writeError && <Alert type="error">{writeError}</Alert>}
        <FormField label={t2(t,'New version description','新しいバージョンの説明')} controlId="agentcore-version-description">
          <Input value={description} disabled={busy} onChange={e => setDescription(e.detail.value)}/>
        </FormField>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || loading || !versions.length} onClick={async () => {
            const current = await agentCoreCall(request,region,'GET',runtimePath(runtime.agentRuntimeId),undefined).catch(e => {setWriteError(e.message); return null;});
            if (!current) return;
            const body = updateInput(current, description);
            write('PUT',runtimePath(runtime.agentRuntimeId),body);
          }}>{t2(t,'Create new version','新しいバージョンを作成')}</Button>
          <Button disabled={busy} onClick={() => write('DELETE',runtimePath(runtime.agentRuntimeId))}>{t2(t,'Delete runtime','ランタイムを削除')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
    {loadError && <Alert type="error">{loadError}</Alert>}
    <Table items={versions} trackBy="agentRuntimeVersion" loading={loading}
      header={<Header variant="h3" counter={'('+versions.length+')'}>{t2(t,'Versions','バージョン')}</Header>}
      empty={<Box>{t2(t,'No versions.','バージョンはありません。')}</Box>}
      columnDefinitions={[
        {id:'version',header:t2(t,'Version','バージョン'),minWidth:90,cell:v => v.agentRuntimeVersion},
        {id:'status',header:t2(t,'Status','状態'),minWidth:110,cell:v => v.status},
        {id:'description',header:t2(t,'Description','説明'),minWidth:160,cell:v => v.description ?? ''},
        {id:'updated',header:t2(t,'Created','作成日時'),minWidth:180,cell:v => v.lastUpdatedAt},
      ]}/>
    <Table items={endpoints} trackBy="name" loading={loading}
      header={<Header variant="h3" counter={'('+endpoints.length+')'}>{t2(t,'Endpoints','エンドポイント')}</Header>}
      empty={<Box>{t2(t,'No endpoints.','エンドポイントはありません。')}</Box>}
      columnDefinitions={[
        {id:'name',header:t2(t,'Name','名前'),minWidth:110,cell:e => e.name},
        {id:'status',header:t2(t,'Status','状態'),minWidth:110,cell:e => e.status},
        {id:'live',header:t2(t,'Live version','稼働中のバージョン'),minWidth:110,cell:e => e.liveVersion ?? '-'},
        {id:'target',header:t2(t,'Target version','目標バージョン'),minWidth:110,cell:e => e.targetVersion ?? '-'},
        {id:'actions',header:t2(t,'Actions','操作'),minWidth:220,cell:e => e.name !== 'DEFAULT' && <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || !latest || e.targetVersion === latest} onClick={() => write('PUT',runtimePath(runtime.agentRuntimeId,'runtime-endpoints/'+encodeURIComponent(e.name)+'/'),{agentRuntimeVersion:latest})}>
            {t2(t,'Move to latest','最新へ移動')}</Button>
          <Button disabled={busy} onClick={() => write('DELETE',runtimePath(runtime.agentRuntimeId,'runtime-endpoints/'+encodeURIComponent(e.name)+'/'))}>{t2(t,'Delete','削除')}</Button>
        </SpaceBetween>},
      ]}
      footer={<form onSubmit={e => {e.preventDefault(); const body = {name:endpointName.trim()}; if (endpointVersion) body.agentRuntimeVersion = endpointVersion.value;
        write('PUT',runtimePath(runtime.agentRuntimeId,'runtime-endpoints/'),body); setEndpointName('');}}>
        <SpaceBetween size="s">
          <FormField label={t2(t,'Endpoint name','エンドポイント名')} controlId="agentcore-endpoint-name"><Input value={endpointName} disabled={busy} onChange={e => setEndpointName(e.detail.value)}/></FormField>
          <FormField label={t2(t,'Endpoint version','エンドポイントのバージョン')}>
            <Select selectedOption={endpointVersion} placeholder={t2(t,'Latest version','最新バージョン')} options={versionOptions} disabled={busy} onChange={e => setEndpointVersion(e.detail.selectedOption)}/>
          </FormField>
          <Button formAction="submit" disabled={busy || !validRuntimeName(endpointName.trim())}>{t2(t,'Create endpoint','エンドポイントを作成')}</Button>
        </SpaceBetween>
      </form>}/>
  </SpaceBetween>;
}

// AgentCoreRuntimes lists every agent runtime of the Region (following each
// nextToken), creates container runtimes and opens one runtime's detail.
export default function AgentCoreRuntimes({request, region, onPending, t}) {
  const [runtimes,setRuntimes] = useState([]);
  const [loading,setLoading] = useState(true);
  const [error,setError] = useState('');
  const [createError,setCreateError] = useState('');
  const [selected,setSelected] = useState(null);
  const [revision,setRevision] = useState(0);
  const [form,setForm] = useState({name:'',containerUri:'',roleArn:'',description:''});
  const [busy,setBusy] = useState(false);
  const gate = useRef(latestOnly());
  useEffect(() => {
    const controller = new AbortController();
    const current = gate.current.begin();
    setLoading(true); setError('');
    listAll(request,region,'/runtimes/','agentRuntimes',controller.signal)
      .then(items => {if (current() && !controller.signal.aborted) {setRuntimes(items); setSelected(s => s && items.find(r => r.agentRuntimeId === s.agentRuntimeId) || null);}})
      .catch(e => {if (current() && !controller.signal.aborted) {setRuntimes([]); setError(e.message);}})
      .finally(() => {if (current() && !controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request,region,revision]);
  async function create() {
    setBusy(true); onPending?.(true); setCreateError('');
    try {
      await agentCoreCall(request,region,'PUT','/runtimes/',{agentRuntimeName:form.name.trim(),...runtimeInput(form)});
      setForm({name:'',containerUri:'',roleArn:'',description:''}); setRevision(r => r+1);
    } catch (e) {
      setCreateError(e.message);
    } finally {
      setBusy(false); onPending?.(false);
    }
  }
  const valid = validRuntimeName(form.name.trim()) && validContainerUri(form.containerUri.trim()) && validRole(form.roleArn.trim());
  return <SpaceBetween size="l">
    {error && <Alert type="error">{error}</Alert>}
    <SelectableTable label={t2(t,'Agent runtimes','エージェントランタイム')} rowName={r => r.agentRuntimeName} items={runtimes} trackBy="agentRuntimeId" loading={loading}
      selectedItems={selected ? [selected] : []} onSelectionChange={e => setSelected(e.detail.selectedItems[0] ?? null)}
      header={<Header variant="h2" counter={'('+runtimes.length+')'}
        description={t2(t,'Runtimes made here name a container image, which is stored but never run. A runtime made with a Python ZIP package (codeConfiguration) can be invoked with an SDK.','ここで作るランタイムはコンテナイメージを指定するため、保存されるだけで実行されません。Python の ZIP パッケージ（codeConfiguration）で作ったランタイムは SDK から呼び出せます。')}
        actions={<Button iconName="refresh" ariaLabel={t2(t,'Refresh runtimes','ランタイムを再読み込み')} disabled={loading} onClick={() => setRevision(r => r+1)}/>}>
        {t2(t,'Agent runtimes','エージェントランタイム')}</Header>}
      empty={<Box>{t2(t,'No agent runtimes.','エージェントランタイムはありません。')}</Box>}
      columnDefinitions={[
        {id:'name',header:t2(t,'Name','名前'),minWidth:140,cell:r => r.agentRuntimeName},
        {id:'id',header:'ID',minWidth:200,cell:r => r.agentRuntimeId},
        {id:'version',header:t2(t,'Latest version','最新バージョン'),minWidth:110,cell:r => r.agentRuntimeVersion},
        {id:'status',header:t2(t,'Status','状態'),minWidth:110,cell:r => r.status},
      ]}
      footer={<form onSubmit={e => {e.preventDefault(); if (valid && !busy) create();}}>
        <SpaceBetween size="s">
          {createError && <Alert type="error">{createError}</Alert>}
          <FormField label={t2(t,'Runtime name','ランタイム名')} controlId="agentcore-name"><Input value={form.name} disabled={busy} onChange={e => setForm({...form,name:e.detail.value})}/></FormField>
          <FormField label={t2(t,'Container image URI','コンテナイメージ URI')} controlId="agentcore-uri"><Input value={form.containerUri} disabled={busy} onChange={e => setForm({...form,containerUri:e.detail.value})}/></FormField>
          <FormField label={t2(t,'Execution role ARN','実行ロール ARN')} controlId="agentcore-role"><Input value={form.roleArn} disabled={busy} onChange={e => setForm({...form,roleArn:e.detail.value})}/></FormField>
          <FormField label={t2(t,'Description','説明')} controlId="agentcore-description"><Input value={form.description} disabled={busy} onChange={e => setForm({...form,description:e.detail.value})}/></FormField>
          <Button formAction="submit" disabled={busy || !valid}>{t2(t,'Create runtime','ランタイムを作成')}</Button>
        </SpaceBetween>
      </form>}/>
    {selected && <RuntimeDetail key={region+'|'+selected.agentRuntimeId} request={request} region={region} runtime={selected} t={t}
      onPending={onPending} onChanged={() => setRevision(r => r+1)}/>}
  </SpaceBetween>;
}
