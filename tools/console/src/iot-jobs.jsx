import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {collectPages, createInput, createProblem, errorText, formatTime, jobRows, jobsPath, latestOnly, loadJob, parseBody} from './iot-jobs.mjs';

const emptyForm = {jobId:'', targets:'', document:'{"operation":"reboot"}', description:''};

export default function IoTJobs({region,account,request,onPending}) {
  const {t} = useLocale();
  const [form,setForm] = useState(emptyForm);
  const [jobs,setJobs] = useState([]);
  const [truncated,setTruncated] = useState(false);
  const [listError,setListError] = useState('');
  const [loading,setLoading] = useState(false);
  const [selected,setSelected] = useState('');
  const [detail,setDetail] = useState(null);
  const [detailError,setDetailError] = useState('');
  const [feedback,setFeedback] = useState(null);
  const [force,setForce] = useState(false);
  const [busy,setBusy] = useState(false);
  const live = useRef(true);
  const lists = useRef(latestOnly());
  const details = useRef(latestOnly());
  const controller = useRef(null);
  const call = useCallback(async (method,path,input,signal)=>{
    const response = await request(path,{method,signal,redirect:'error',
      headers:{'X-Simulator-Service':'iot','X-Simulator-Region':region,...(input?{'Content-Type':'application/json'}:{})},
      ...(input?{body:JSON.stringify(input)}:{})});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(errorText(response.status,body));
    return body;
  },[region,request]);
  useEffect(()=>()=>{live.current=false;controller.current?.abort();},[]);
  const loadList = useCallback(async ()=>{
    const ticket = lists.current.begin();
    const current = ()=>live.current&&lists.current.current(ticket);
    setLoading(true);setListError('');
    try {
      const page = await collectPages(token=>call('GET',jobsPath(token)),r=>r.jobs);
      if(current()) {setJobs(jobRows(page.items));setTruncated(page.truncated);}
    } catch(error) {if(current()) setListError(error.message);}
    finally {if(current()) setLoading(false);}
  },[call]);
  useEffect(()=>{loadList();},[loadList]);
  // Selecting a job aborts the load of the previous one and clears its
  // detail; only the newest ticket may publish.
  const select = useCallback(async id=>{
    controller.current?.abort();
    setSelected(id);setDetail(null);setDetailError('');
    if(!id) {details.current.cancel();return;}
    const ticket = details.current.begin();
    const abort = new AbortController();
    controller.current = abort;
    const current = ()=>live.current&&details.current.current(ticket);
    try {
      const loaded = await loadJob(call,id,abort.signal);
      if(current()) setDetail({id,...loaded});
    } catch(error) {if(current()&&error.name!=='AbortError') setDetailError(error.message);}
  },[call]);
  async function act(work,done) {
    if(busy) return;
    setBusy(true);onPending(true);setFeedback(null);
    try {
      const message = await work();
      if(live.current) setFeedback({type:'success',message});
      await loadList();
      if(live.current) await done();
    } catch(error) {if(live.current) setFeedback({type:'error',message:error.message});}
    finally {if(live.current) setBusy(false);onPending(false);}
  }
  const createJob = ()=>act(async ()=>{
    await call('PUT','/jobs/'+encodeURIComponent(form.jobId),createInput(form,region,account));
    return t('Job created: ','ジョブを作成しました: ')+form.jobId;
  },()=>select(form.jobId));
  // A write names the job whose detail is shown, never another selection.
  const change = (kind,id)=>act(async ()=>{
    const query = force?'?force=true':'';
    if(kind==='cancel') await call('PUT','/jobs/'+encodeURIComponent(id)+'/cancel'+query,{});
    else await call('DELETE','/jobs/'+encodeURIComponent(id)+query);
    return (kind==='cancel'?t('Job canceled: ','ジョブをキャンセルしました: '):t('Job deleted: ','ジョブを削除しました: '))+id;
  },()=>select(kind==='cancel'?id:''));
  const problem = createProblem(form);
  const shown = detail&&detail.id===selected ? detail : null;
  const field = (key,en,ja)=><FormField key={key} label={t(en,ja)}
    errorText={form[key]&&problem===key?t('Invalid value','値が正しくありません'):''}>
    <Input value={form[key]} disabled={busy} onChange={({detail})=>setForm(current=>({...current,[key]:detail.value}))}/></FormField>;
  return <Container header={<Header variant="h2" description={t('Snapshot jobs for things and static thing groups, and the state of each execution that devices report through the Jobs data plane.','モノと静的モノグループに対するスナップショットジョブと、デバイスが Jobs データプレーンで報告する各実行の状態です。')}>{t('Jobs (Device Management)','ジョブ (Device Management)')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        {field('jobId','Job ID','ジョブ ID')}
        {field('description','Description (optional)','説明（任意）')}
      </SpaceBetween>
      <FormField label={t('Targets','ターゲット')} description={t('One thing name per line, or group:<thing group name>.','1 行に 1 つのモノの名前、または group:<モノグループ名>。')}
        errorText={form.targets&&problem==='targets'?t('Invalid value','値が正しくありません'):''}>
        <Textarea value={form.targets} rows={3} disabled={busy} onChange={({detail})=>setForm(current=>({...current,targets:detail.value}))}/></FormField>
      <FormField label={t('Job document','ジョブドキュメント')} errorText={problem==='document'?t('Invalid value','値が正しくありません'):''}>
        <Textarea value={form.document} rows={3} disabled={busy} onChange={({detail})=>setForm(current=>({...current,document:detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy||!!problem} onClick={createJob}>{t('Create job','ジョブを作成')}</Button>
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
      {listError&&<Alert type="error" header={t('Jobs could not be listed','ジョブを一覧できませんでした')}>{listError}</Alert>}
      {truncated&&<Alert type="warning">{t('Only the first 5000 jobs are shown.','最初の 5000 件のジョブだけを表示しています。')}</Alert>}
      <SelectableTable label={t('Jobs','ジョブ')} rowName={j => j.id} variant="embedded" loading={loading} loadingText={t('Loading','読み込み中')} items={jobs} trackBy="id"
        selectedItems={jobs.filter(j=>j.id===selected)} onSelectionChange={({detail})=>select(detail.selectedItems[0]?.id||'')}
        header={<Header counter={'('+jobs.length+')'} actions={<Button iconName="refresh" disabled={busy||loading} onClick={loadList}>{t('Refresh','更新')}</Button>}>{t('Jobs','ジョブ')}</Header>}
        empty={<Box textAlign="center">{t('No jobs','ジョブはありません')}</Box>}
        columnDefinitions={[{id:'id',header:t('Job ID','ジョブ ID'),cell:j=>j.id,minWidth:180},{id:'status',header:t('Status','ステータス'),cell:j=>j.status,minWidth:130},
          {id:'created',header:t('Created','作成日時'),cell:j=>formatTime(j.created),minWidth:200},{id:'completed',header:t('Completed','完了日時'),cell:j=>formatTime(j.completed),minWidth:200}]}/>
      {detailError&&<Alert type="error" header={t('Job could not be loaded','ジョブを読み込めませんでした')}>{detailError}</Alert>}
      {shown&&<SpaceBetween size="s">
        <KeyValuePairs columns={3} items={[{label:t('Status','ステータス'),value:shown.job.status},
          {label:t('Description','説明'),value:shown.job.description||'-'},{label:t('Targets','ターゲット'),value:(shown.job.targets||[]).join(', ')},
          {label:t('Created','作成日時'),value:formatTime(shown.job.createdAt)},{label:t('Completed','完了日時'),value:formatTime(shown.job.completedAt)||'-'},
          {label:t('Reason code','理由コード'),value:shown.job.reasonCode||'-'}]}/>
        <SpaceBetween direction="horizontal" size="s">
          <Checkbox checked={force} disabled={busy} onChange={({detail})=>setForce(detail.checked)}>{t('Force (include IN_PROGRESS)','強制 (IN_PROGRESS を含む)')}</Checkbox>
          <Button disabled={busy||shown.job.status!=='IN_PROGRESS'} onClick={()=>change('cancel',shown.id)}>{t('Cancel job','ジョブをキャンセル')}</Button>
          <Button disabled={busy} onClick={()=>change('delete',shown.id)}>{t('Delete job','ジョブを削除')}</Button>
        </SpaceBetween>
        {shown.truncated&&<Alert type="warning">{t('Only the first 5000 executions are shown.','最初の 5000 件の実行だけを表示しています。')}</Alert>}
        <Table variant="embedded" items={shown.executions} trackBy="thing" header={<Header counter={'('+shown.executions.length+')'}>{t('Executions','実行')}</Header>}
          empty={<Box textAlign="center">{t('No executions','実行はありません')}</Box>}
          columnDefinitions={[{id:'thing',header:t('Thing','モノ'),cell:x=>x.thing,minWidth:160},{id:'status',header:t('Status','ステータス'),cell:x=>x.status,minWidth:130},
            {id:'queued',header:t('Queued','キュー投入'),cell:x=>formatTime(x.queued),minWidth:200},{id:'started',header:t('Started','開始'),cell:x=>formatTime(x.started),minWidth:200},
            {id:'updated',header:t('Last updated','最終更新'),cell:x=>formatTime(x.updated),minWidth:200}]}/>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
