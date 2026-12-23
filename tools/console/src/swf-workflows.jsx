import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {collectPages, domainRows, executionRows, formatTime, parseBody, startInput, startProblem, targetFor, validName, validRetention} from './swf-workflows.mjs';

const emptyStart = {workflowId:'', typeName:'', typeVersion:'', input:''};

export default function SimpleWorkflow({region,request,onPending}) {
  const {t} = useLocale();
  const [domains,setDomains] = useState([]);
  const [domain,setDomain] = useState('');
  const [executions,setExecutions] = useState([]);
  const [events,setEvents] = useState([]);
  const [selected,setSelected] = useState(null);
  const [name,setName] = useState('');
  const [retention,setRetention] = useState('7');
  const [start,setStart] = useState(emptyStart);
  const [feedback,setFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const [loading,setLoading] = useState(false);
  const live = useRef(true);
  const call = useCallback(async (operation,input,signal)=>{
    const response = await request('/',{method:'POST',signal,redirect:'error',
      headers:{'Content-Type':'application/x-amz-json-1.0','X-Simulator-Region':region,'X-Amz-Target':targetFor(operation)},
      body:JSON.stringify(input)});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(body.message||body.Message||body.__type||'HTTP '+response.status);
    return body;
  },[region,request]);
  useEffect(()=>()=>{live.current=false;},[]);
  const loadDomains = useCallback(async ()=>{
    setLoading(true);
    try {
      const all = [];
      for(const status of ['REGISTERED','DEPRECATED']) {
        const page = await collectPages(token=>call('ListDomains',{registrationStatus:status,...(token?{nextPageToken:token}:{})}),r=>r.domainInfos);
        all.push(...page.items);
      }
      if(!live.current) return;
      const rows = domainRows(all);
      setDomains(rows);setDomain(current=>rows.some(r=>r.name===current)?current:(rows[0]?.name||''));
    } catch(error) {if(live.current) setFeedback({type:'error',message:error.message});}
    finally {if(live.current) setLoading(false);}
  },[call]);
  // Each execution load takes a generation; only the latest one publishes, so a
  // slower answer for a domain no longer selected cannot replace the rows.
  const generation = useRef(0);
  // An action can answer after another domain or execution is selected. Its
  // reload must not take a generation, and its history must not be shown.
  const shownDomain = useRef(domain);
  shownDomain.current = domain;
  const shownExecution = useRef(null);
  shownExecution.current = selected?.key??null;
  const loadExecutions = useCallback(async ()=>{
    if(domain!==shownDomain.current) return;
    const mine = ++generation.current;
    const current = ()=>live.current&&generation.current===mine;
    if(!domain) {setExecutions([]);return;}
    setLoading(true);
    try {
      const filter = {oldestDate:0};
      const open = await collectPages(token=>call('ListOpenWorkflowExecutions',{domain,startTimeFilter:filter,...(token?{nextPageToken:token}:{})}),r=>r.executionInfos);
      const closed = await collectPages(token=>call('ListClosedWorkflowExecutions',{domain,startTimeFilter:filter,...(token?{nextPageToken:token}:{})}),r=>r.executionInfos);
      if(current()) setExecutions(executionRows(open.items,closed.items));
    } catch(error) {if(current()) setFeedback({type:'error',message:error.message});}
    finally {if(current()) setLoading(false);}
  },[call,domain]);
  useEffect(()=>{loadDomains();},[loadDomains]);
  useEffect(()=>{setSelected(null);setEvents([]);loadExecutions();},[loadExecutions]);
  async function run(label,action) {
    if(busy) return;
    setBusy(true);onPending(true);setFeedback(null);
    try {await action();if(live.current) setFeedback({type:'success',message:label});}
    catch(error) {if(live.current) setFeedback({type:'error',message:error.message});}
    finally {if(live.current){setBusy(false);}onPending(false);}
  }
  const problem = startProblem(start);
  return <Container header={<Header variant="h2">{t('Workflows','ワークフロー')}</Header>}>
    <SpaceBetween size="m">
      <SelectableTable label={t('Domains','ドメイン')} rowName={d => d.name}
        variant="embedded" loading={loading} loadingText={t('Loading','読み込み中')} items={domains} trackBy="name"
        selectedItems={domains.filter(d=>d.name===domain)} onSelectionChange={({detail})=>setDomain(detail.selectedItems[0]?.name||'')}
        header={<Header counter={'('+domains.length+')'} actions={<Button iconName="refresh" disabled={busy||loading} onClick={loadDomains}>{t('Refresh','更新')}</Button>}>{t('Domains','ドメイン')}</Header>}
        empty={<Box textAlign="center">{t('No domains','ドメインがありません')}</Box>}
        columnDefinitions={[{id:'name',header:t('Name','名前'),cell:d=>d.name,minWidth:140},{id:'status',header:t('Status','ステータス'),cell:d=>d.status,minWidth:120},
          {id:'description',header:t('Description','説明'),cell:d=>d.description,minWidth:160}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('New domain name','新しいドメイン名')}><Input value={name} disabled={busy} onChange={({detail})=>setName(detail.value)}/></FormField>
        <FormField label={t('Retention in days (NONE or 0-90)','保持日数（NONE または 0〜90）')}><Input value={retention} disabled={busy} onChange={({detail})=>setRetention(detail.value)}/></FormField>
        <Button variant="primary" disabled={busy||!validName(name)||!validRetention(retention)} onClick={()=>run(t('Domain registered','ドメインを登録しました'),async()=>{
          await call('RegisterDomain',{name,workflowExecutionRetentionPeriodInDays:retention.trim()});setName('');await loadDomains();})}>{t('Register domain','ドメインを登録')}</Button>
      </SpaceBetween>
      <SelectableTable label={t('Executions','実行')} rowName={e => e.workflowId + ' ' + e.runId}
        variant="embedded" loading={loading} loadingText={t('Loading','読み込み中')} items={executions} trackBy="key"
        selectedItems={executions.filter(e=>e.key===selected?.key)}
        onSelectionChange={({detail})=>{const item=detail.selectedItems[0]||null;setSelected(item);setEvents([]);}}
        header={<Header counter={'('+executions.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||!selected} onClick={()=>run(t('History loaded','履歴を読み込みました'),async()=>{
            const page = await collectPages(token=>call('GetWorkflowExecutionHistory',{domain,execution:{workflowId:selected.workflowId,runId:selected.runId},...(token?{nextPageToken:token}:{})}),r=>r.events);
            if(shownDomain.current===domain&&shownExecution.current===selected.key) setEvents(page.items);})}>{t('Show history','履歴を表示')}</Button>
          <Button disabled={busy||selected?.status!=='OPEN'} onClick={()=>run(t('Execution terminated','実行を終了しました'),async()=>{
            await call('TerminateWorkflowExecution',{domain,workflowId:selected.workflowId,runId:selected.runId,reason:'console'});await loadExecutions();})}>{t('Terminate','終了')}</Button></SpaceBetween>}>{t('Executions','実行')}</Header>}
        empty={<Box textAlign="center">{t('No executions','実行がありません')}</Box>}
        columnDefinitions={[{id:'id',header:t('Workflow ID','ワークフロー ID'),cell:e=>e.workflowId,minWidth:160},{id:'type',header:t('Type','タイプ'),cell:e=>e.type,minWidth:140},
          {id:'status',header:t('Status','ステータス'),cell:e=>e.status+(e.closeStatus?' / '+e.closeStatus:''),minWidth:170},
          {id:'started',header:t('Started','開始'),cell:e=>formatTime(e.started),minWidth:200}]}/>
      {events.length>0&&<Table variant="embedded" items={events} trackBy="eventId" header={<Header counter={'('+events.length+')'}>{t('History','履歴')}</Header>}
        columnDefinitions={[{id:'id',header:'#',cell:e=>e.eventId,minWidth:60},{id:'type',header:t('Event','イベント'),cell:e=>e.eventType,minWidth:240},
          {id:'time',header:t('Time','時刻'),cell:e=>formatTime(e.eventTimestamp),minWidth:200}]}/>}
      <SpaceBetween direction="horizontal" size="s">
        {[['workflowId','Workflow ID','ワークフロー ID'],['typeName','Workflow type name','ワークフロータイプ名'],['typeVersion','Version','バージョン'],['input','Input (optional)','入力（任意）']].map(([key,en,ja])=>
          <FormField key={key} label={t(en,ja)}><Input value={start[key]} disabled={busy} onChange={({detail})=>setStart(current=>({...current,[key]:detail.value}))}/></FormField>)}
        <Button variant="primary" disabled={busy||!domain||!!problem} onClick={()=>run(t('Execution started','実行を開始しました'),async()=>{
          await call('StartWorkflowExecution',startInput(domain,start));setStart(emptyStart);await loadExecutions();})}>{t('Start execution','実行を開始')}</Button>
      </SpaceBetween>
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
