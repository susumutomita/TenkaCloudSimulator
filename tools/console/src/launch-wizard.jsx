import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {collectPages, deploymentRows, dryRunPassed, eventRows, fieldRows, formatTime, hasNext, latestLoader, loadLatest, lwCall, pageRequest,
  parseSpecifications, selectionAfterPage, statusType, storeNextToken, validDeploymentName} from './launch-wizard.mjs';

const PAGE = 10;

export default function LaunchWizard({region,request,onPending}) {
  const {t} = useLocale();
  const call = useCallback((operation,input,signal)=>lwCall(request,region,operation,input,signal),[request,region]);
  const loaders = useRef(null);
  if(!loaders.current) loaders.current = {workloads:latestLoader(),patterns:latestLoader(),detail:latestLoader(),list:latestLoader(),events:latestLoader()};
  const alive = useRef(true);
  useEffect(()=>()=>{alive.current=false;Object.values(loaders.current).forEach(l=>l.cancel());},[]);

  // Workload definitions: each list keeps its own error.
  const [workloads,setWorkloads] = useState([]);
  const [workload,setWorkload] = useState('');
  const [workloadError,setWorkloadError] = useState(null);
  const [patterns,setPatterns] = useState([]);
  const [pattern,setPattern] = useState('');
  const [patternError,setPatternError] = useState(null);
  const [detail,setDetail] = useState(null);
  const [detailError,setDetailError] = useState(null);
  const [name,setName] = useState('');
  const [specs,setSpecs] = useState('{}');
  const [createFeedback,setCreateFeedback] = useState(null);
  // Deployments and the events of the selected one.
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const shownPage = useRef(0);
  const [listError,setListError] = useState(null);
  const [listing,setListing] = useState(true);
  const [selected,setSelected] = useState(null);
  const [events,setEvents] = useState([]);
  const [eventsError,setEventsError] = useState(null);
  const [eventsLoading,setEventsLoading] = useState(false);
  const [deleteFeedback,setDeleteFeedback] = useState(null);
  const [confirm,setConfirm] = useState(null);
  const [busy,setBusy] = useState(false);

  const loadWorkloads = useCallback(async ()=>{
    const load = loaders.current.workloads.start();
    setWorkloadError(null);
    try {
      const all = await collectPages(token=>call('ListWorkloads',token?{nextToken:token}:{},load.signal),r=>r.workloads);
      if(!load.latest()) return;
      setWorkloads(all.items);
      setWorkload(current=>all.items.some(w=>w.workloadName===current)?current:(all.items[0]?.workloadName||''));
    } catch(error) {if(load.latest()&&alive.current) setWorkloadError(error.message);}
  },[call]);
  useEffect(()=>{loadWorkloads();},[loadWorkloads]);

  // A new workload clears the old patterns and detail before loading its own.
  useEffect(()=>{
    setPatterns([]);setPattern('');setDetail(null);setPatternError(null);setDetailError(null);
    loaders.current.detail.cancel();
    if(!workload) {loaders.current.patterns.cancel();return;}
    const load = loaders.current.patterns.start();
    collectPages(token=>call('ListWorkloadDeploymentPatterns',{workloadName:workload,...(token?{nextToken:token}:{})},load.signal),r=>r.workloadDeploymentPatterns)
      .then(all=>{if(load.latest()){setPatterns(all.items);setPattern(all.items[0]?.deploymentPatternName||'');}})
      .catch(error=>{if(load.latest()&&alive.current) setPatternError(error.message);});
  },[call,workload]);

  useEffect(()=>{
    setDetail(null);setDetailError(null);
    if(!workload||!pattern) {loaders.current.detail.cancel();return;}
    const load = loaders.current.detail.start();
    call('GetWorkloadDeploymentPattern',{workloadName:workload,deploymentPatternName:pattern},load.signal)
      .then(result=>{if(load.latest()) setDetail(result.workloadDeploymentPattern||null);})
      .catch(error=>{if(load.latest()&&alive.current) setDetailError(error.message);});
  },[call,workload,pattern]);

  const loadDeployments = useCallback(async (page,list)=>{
    const load = loaders.current.list.start();
    setListing(true);setListError(null);
    try {
      const result = await call('ListDeployments',pageRequest(list,page,PAGE),load.signal);
      if(!load.latest()) return;
      const listed = deploymentRows(result);
      setRows(listed);setTokens(storeNextToken(list,page,result.nextToken));
      const samePage = shownPage.current===page;
      shownPage.current = page;setIndex(page);
      setSelected(selected=>selectionAfterPage(selected,listed,samePage));
    } catch(error) {if(load.latest()&&alive.current) setListError(error.message);}
    finally {if(load.latest()&&alive.current) setListing(false);}
  },[call]);
  useEffect(()=>{loadDeployments(0,[]);},[loadDeployments]);

  // A new deployment selection drops the old events before loading its own.
  useEffect(()=>{
    setEvents([]);setEventsError(null);
    if(!selected) {loaders.current.events.cancel();setEventsLoading(false);return;}
    loadLatest(loaders.current.events,
      signal=>collectPages(token=>call('ListDeploymentEvents',{deploymentId:selected,...(token?{nextToken:token}:{})},signal),r=>r.deploymentEvents),
      {start:()=>setEventsLoading(true),
       result:all=>{if(alive.current) setEvents(eventRows(all.items));},
       failure:error=>{if(alive.current) setEventsError(error.message);},
       done:()=>{if(alive.current) setEventsLoading(false);}});
  },[call,selected]);

  async function write(action,setFeedback) {
    if(busy) return;
    setBusy(true);onPending(true);setFeedback(null);
    try {const message = await action();if(alive.current) setFeedback({type:'success',message});}
    catch(error) {if(alive.current) setFeedback({type:'error',message:error.message});}
    finally {if(alive.current) setBusy(false);onPending(false);}
  }
  const parsed = parseSpecifications(specs);
  // The detail must belong to the current selection before a create uses it.
  const ready = detail&&detail.workloadName===workload&&detail.deploymentPatternName===pattern;
  const canCreate = !busy&&ready&&validDeploymentName(name)&&!parsed.error;
  function create(dryRun) {
    const input = {workloadName:workload,deploymentPatternName:pattern,name,specifications:parsed.value,...(dryRun?{dryRun:true}:{})};
    return write(async()=>{
      try {await call('CreateDeployment',input);}
      catch(error) {
        if(dryRun&&dryRunPassed(error)) return t('Dry run passed: the request would be accepted.','ドライラン成功: このリクエストは受け付けられます。');
        throw error;
      }
      if(dryRun) return t('Dry run passed.','ドライラン成功。');
      await loadDeployments(0,[]);
      return t('Deployment recorded. The simulator does not provision workloads, so its status is FAILED.','デプロイを記録しました。シミュレーターはワークロードをプロビジョニングしないため、ステータスは FAILED です。');
    },setCreateFeedback);
  }
  const specProblem = {json:t('Enter one JSON object.','JSON オブジェクトを 1 つ入力してください。'),object:t('Enter one JSON object.','JSON オブジェクトを 1 つ入力してください。'),
    count:t('Enter 1 to 100 specifications.','仕様を 1〜100 個入力してください。'),string:t('Every value must be a string.','すべての値は文字列にしてください。')}[parsed.error];
  const fields = fieldRows(detail);

  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Workload definitions come from the operator file named at start-up; they are not AWS content.','ワークロード定義は起動時に指定したオペレーターのファイルから読み込みます。AWS のコンテンツではありません。')}
      actions={<Button iconName="refresh" onClick={loadWorkloads}>{t('Refresh','更新')}</Button>}>{t('Workloads','ワークロード')}</Header>}>
      <SpaceBetween size="m">
        {workloadError&&<Alert type="error">{workloadError}</Alert>}
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Workload','ワークロード')}>
            <Select selectedOption={workload?{value:workload,label:workload}:null} placeholder={t('No workloads','ワークロードがありません')} disabled={!workloads.length}
              onChange={({detail})=>setWorkload(detail.selectedOption.value)} options={workloads.map(w=>({value:w.workloadName,label:w.workloadName,description:w.displayName}))}/>
          </FormField>
          <FormField label={t('Deployment pattern','デプロイパターン')}>
            <Select selectedOption={pattern?{value:pattern,label:pattern}:null} placeholder={t('No patterns','パターンがありません')} disabled={!patterns.length}
              onChange={({detail})=>setPattern(detail.selectedOption.value)} options={patterns.map(p=>({value:p.deploymentPatternName,label:p.deploymentPatternName,description:p.status}))}/>
          </FormField>
        </SpaceBetween>
        {patternError&&<Alert type="error">{patternError}</Alert>}
        {detailError&&<Alert type="error">{detailError}</Alert>}
        {detail&&<Table variant="embedded" items={fields} trackBy="name" header={<Header counter={'('+fields.length+')'} description={detail.status}>{t('Specifications','仕様')}</Header>}
          columnDefinitions={[{id:'name',header:t('Name','名前'),cell:f=>f.name,minWidth:180},{id:'required',header:t('Required','必須'),cell:f=>f.required,minWidth:90},
            {id:'allowed',header:t('Allowed values','許可される値'),cell:f=>f.allowed,minWidth:160},{id:'conditions',header:t('Conditions','条件'),cell:f=>f.conditions,minWidth:180},
            {id:'description',header:t('Description','説明'),cell:f=>f.description,minWidth:200}]}/>}
        <FormField label={t('Deployment name','デプロイ名')} constraintText={t('1 to 50 letters, digits, _ . or -','英数字と _ . - で 1〜50 文字')}>
          <Input value={name} disabled={busy} onChange={({detail})=>setName(detail.value)}/>
        </FormField>
        <FormField label={t('Specifications (JSON object of strings)','仕様（文字列値の JSON オブジェクト）')} errorText={specs.trim()&&specProblem}>
          <Textarea value={specs} rows={6} disabled={busy} onChange={({detail})=>setSpecs(detail.value)}/>
        </FormField>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={!canCreate} onClick={()=>create(true)}>{t('Dry run','ドライラン')}</Button>
          <Button variant="primary" disabled={!canCreate} onClick={()=>create(false)}>{t('Create deployment','デプロイを作成')}</Button>
        </SpaceBetween>
        {createFeedback&&<Alert type={createFeedback.type}>{createFeedback.message}</Alert>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2">{t('Deployments','デプロイ')}</Header>}>
      <SpaceBetween size="m">
        {listError&&<Alert type="error">{listError}</Alert>}
        <SelectableTable label={t('Deployments','デプロイ')} rowName={d => d.name + ' ' + d.id}
          variant="embedded" loading={listing} loadingText={t('Loading','読み込み中')} items={rows} trackBy="id"
          selectedItems={rows.filter(r=>r.id===selected)} onSelectionChange={({detail})=>setSelected(detail.selectedItems[0]?.id||null)}
          header={<Header counter={'('+rows.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
            <Button iconName="refresh" disabled={busy} onClick={()=>loadDeployments(0,[])}>{t('Refresh','更新')}</Button>
            <Button disabled={busy||listing||index===0} onClick={()=>loadDeployments(index-1,tokens)}>{t('Previous','前へ')}</Button>
            <Button disabled={busy||listing||!hasNext(tokens,index)} onClick={()=>loadDeployments(index+1,tokens)}>{t('Next','次へ')}</Button>
            <Button disabled={busy||listing||!selected} onClick={()=>setConfirm(selected)}>{t('Delete','削除')}</Button></SpaceBetween>}>{t('Deployments','デプロイ')}</Header>}
          empty={<Box textAlign="center">{t('No deployments','デプロイがありません')}</Box>}
          columnDefinitions={[{id:'name',header:t('Name','名前'),cell:d=>d.name,minWidth:140},{id:'workload',header:t('Workload','ワークロード'),cell:d=>d.workloadName,minWidth:120},
            {id:'pattern',header:t('Pattern','パターン'),cell:d=>d.patternName,minWidth:120},
            {id:'status',header:t('Status','ステータス'),cell:d=><StatusIndicator type={statusType(d.status)}>{d.status}</StatusIndicator>,minWidth:120},
            {id:'created',header:t('Created','作成日時'),cell:d=>formatTime(d.createdAt),minWidth:200},{id:'id',header:'ID',cell:d=>d.id,minWidth:280}]}/>
        {deleteFeedback&&<Alert type={deleteFeedback.type}>{deleteFeedback.message}</Alert>}
        {eventsError&&<Alert type="error">{eventsError}</Alert>}
        {selected&&<Table variant="embedded" loading={eventsLoading} loadingText={t('Loading events','イベントを読み込み中')} items={events} trackBy="key" header={<Header counter={'('+events.length+')'}>{t('Events','イベント')}</Header>}
          empty={<Box textAlign="center">{t('No events','イベントがありません')}</Box>}
          columnDefinitions={[{id:'name',header:t('Event','イベント'),cell:e=>e.name,minWidth:180},
            {id:'status',header:t('Status','ステータス'),cell:e=><StatusIndicator type={statusType(e.status)}>{e.status}</StatusIndicator>,minWidth:120},
            {id:'reason',header:t('Reason','理由'),cell:e=>e.statusReason,minWidth:240},{id:'time',header:t('Time','時刻'),cell:e=>formatTime(e.timestamp),minWidth:200}]}/>}
      </SpaceBetween>
    </Container>
    <Modal visible={!!confirm} onDismiss={()=>setConfirm(null)} header={t('Delete deployment','デプロイを削除')}
      footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
        <Button variant="link" onClick={()=>setConfirm(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" disabled={busy} onClick={()=>{const id=confirm;setConfirm(null);write(async()=>{
          const result = await call('DeleteDeployment',{deploymentId:id});
          if(alive.current) setSelected(current=>current===id?null:current);
          await loadDeployments(0,[]);
          return t('Deployment deleted: ','デプロイを削除しました: ')+(result.status||'');},setDeleteFeedback);}}>{t('Delete','削除')}</Button>
      </SpaceBetween></Box>}>{t('The deployment and its events are removed.','デプロイとそのイベントを削除します。')} {confirm}</Modal>
  </SpaceBetween>;
}
