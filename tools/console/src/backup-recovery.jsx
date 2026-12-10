import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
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
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';
import {backupInput, backupRequest, hasNext, listVaults, loadJobs, loadPoints, parseBody, restoreInput, statusType} from './backup-recovery.mjs';

const PAGE = 10;

// AWS Backup on-demand backups of Timestream tables, their recovery points,
// restores into new tables and the job history, read from the native API.
export default function BackupRecovery({region,request,onPending}) {
  const {t} = useLocale();
  const [vaults,setVaults] = useState([]);
  const [vault,setVault] = useState('');
  const [points,setPoints] = useState({rows:[],tokens:[],index:0});
  const [jobs,setJobs] = useState({operation:'ListBackupJobs',rows:[],tokens:[],index:0});
  const [form,setForm] = useState({resource:'',role:'',deleteAfterDays:''});
  const [restore,setRestore] = useState(null);
  const [remove,setRemove] = useState(null);
  const [feedback,setFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const [loading,setLoading] = useState(true);
  const active = useRef(null);
  const alive = useRef(true);
  useEffect(()=>()=>{alive.current=false;if(active.current){active.current.abort();onPending(false);}},[]);

  function caller(controller) {
    return async (operation,input)=>{
      const {path,options} = backupRequest(operation,input,region);
      const response = await request(path,{...options,signal:controller.signal});
      const result = parseBody(await response.text());
      if(!response.ok) throw Error(result.Message||result.message||'HTTP '+response.status);
      return result;
    };
  }
  async function run(work) {
    if(active.current) return;
    const controller = new AbortController();
    active.current=controller;setBusy(true);onPending(true);
    try {await work(caller(controller),()=>active.current===controller&&alive.current);}
    catch(error) {if(alive.current&&active.current===controller)setFeedback({type:'error',message:error.message});}
    finally {if(active.current===controller){active.current=null;if(alive.current){setBusy(false);setLoading(false);}onPending(false);}}
  }
  async function refresh(call,current,name,jobView) {
    const list = await listVaults(call);
    const chosen = list.some(v=>v.name===name)?name:(list[0]?.name||'');
    const page = chosen?await loadPoints(call,chosen,[],0,PAGE):{rows:[],tokens:[]};
    const history = await loadJobs(call,jobView.operation,[],0,PAGE);
    if(!current()) return;
    setVaults(list);setVault(chosen);setPoints({...page,index:0});setJobs({operation:jobView.operation,...history,index:0});
  }
  useEffect(()=>{run((call,current)=>refresh(call,current,'',jobs));},[]);

  function pointsPage(index) {
    run(async (call,current)=>{const page=await loadPoints(call,vault,points.tokens,index,PAGE);if(current())setPoints({...page,index});});
  }
  function jobsPage(operation,index,tokens) {
    run(async (call,current)=>{const page=await loadJobs(call,operation,tokens,index,PAGE);if(current())setJobs({operation,...page,index});});
  }
  function chooseVault(name) {
    run(async (call,current)=>{const page=await loadPoints(call,name,[],0,PAGE);if(current()){setVault(name);setPoints({...page,index:0});}});
  }
  function backup() {
    const built = backupInput({vault,...form});
    if(built.error){setFeedback({type:'error',message:t('Check the '+built.error+' value.',built.error+' の値を確認してください。')});return;}
    setFeedback(null);
    run(async (call,current)=>{
      const result = await call('StartBackupJob',built.input);
      if(current()) setFeedback({type:'success',message:t('Backup completed: ','バックアップが完了しました: ')+result.RecoveryPointArn});
      await refresh(call,current,vault,{operation:'ListBackupJobs'});
    });
  }
  function startRestore() {
    const built = restoreInput({point:restore.point,database:restore.database,table:restore.table,memoryHours:restore.memoryHours});
    if(built.error){setFeedback({type:'error',message:t('Check the '+built.error+' value.',built.error+' の値を確認してください。')});return;}
    setRestore(null);setFeedback(null);
    run(async (call,current)=>{
      const result = await call('StartRestoreJob',built.input);
      const job = await call('DescribeRestoreJob',{RestoreJobId:result.RestoreJobId});
      if(current()) setFeedback(job.Status==='COMPLETED'
        ?{type:'success',message:t('Restored into ','復元先: ')+job.CreatedResourceArn}
        :{type:'error',message:t('Restore failed: ','復元に失敗しました: ')+(job.StatusMessage||job.Status)});
      await refresh(call,current,vault,{operation:'ListRestoreJobs'});
    });
  }
  function deletePoint() {
    const arn = remove;
    setRemove(null);setFeedback(null);
    run(async (call,current)=>{
      await call('DeleteRecoveryPoint',{BackupVaultName:vault,RecoveryPointArn:arn});
      if(current()) setFeedback({type:'success',message:t('Recovery point deleted. Restored tables are kept.','復旧ポイントを削除しました。復元済みのテーブルは残ります。')});
      await refresh(call,current,vault,jobs);
    });
  }
  const pointColumns = [
    {id:'arn',header:t('Recovery point','復旧ポイント'),minWidth:300,cell:row=>row.arn},
    {id:'resource',header:t('Source table','元のテーブル'),minWidth:260,cell:row=>row.resource},
    {id:'status',header:t('Status','状態'),minWidth:120,cell:row=><StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
    {id:'storage',header:t('Storage class','ストレージクラス'),minWidth:120,cell:row=>row.storage},
    {id:'created',header:t('Created','作成日時'),minWidth:200,cell:row=>row.created},
    {id:'deleteAt',header:t('Deleted at','削除日時'),minWidth:200,cell:row=>row.deleteAt||t('Kept until deleted','削除するまで保持')},
    {id:'actions',header:t('Actions','操作'),minWidth:200,cell:row=><SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy} onClick={()=>setRestore({point:row.arn,database:'',table:'',memoryHours:''})}>{t('Restore','復元')}</Button>
      <Button disabled={busy} onClick={()=>setRemove(row.arn)}>{t('Delete','削除')}</Button></SpaceBetween>}
  ];
  const jobColumns = [
    {id:'id',header:t('Job ID','ジョブ ID'),minWidth:300,cell:row=>row.id},
    {id:'state',header:t('State','状態'),minWidth:120,cell:row=><StatusIndicator type={statusType(row.state)}>{row.state}</StatusIndicator>},
    {id:'resource',header:jobs.operation==='ListBackupJobs'?t('Source table','元のテーブル'):t('Restored table','復元したテーブル'),minWidth:260,cell:row=>row.resource},
    {id:'created',header:t('Created','作成日時'),minWidth:200,cell:row=>row.created},
    {id:'message',header:t('Message','メッセージ'),minWidth:200,cell:row=>row.message}
  ];
  return <Container header={<Header variant="h2" description={t('On-demand backups copy the records of an Amazon Timestream for LiveAnalytics table; a restore writes them into a new table. Plans never start jobs.','オンデマンドバックアップは Amazon Timestream for LiveAnalytics テーブルのレコードをコピーし、復元は新しいテーブルに書き込みます。プランはジョブを開始しません。')}>{t('Backups and restores','バックアップと復元')}</Header>}>
    <SpaceBetween size="m">
      {feedback&&<Alert type={feedback.type} dismissible onDismiss={()=>setFeedback(null)}>{feedback.message}</Alert>}
      <FormField label={t('Backup vault','バックアップボールト')} description={vaults.length===0&&!loading?t('Create a backup vault first.','先にバックアップボールトを作成してください。'):undefined}>
        <Select selectedOption={vault?{value:vault,label:vault}:null} disabled={busy||vaults.length===0} placeholder={t('Choose a vault','ボールトを選択')}
          options={vaults.map(v=>({value:v.name,label:v.name,description:v.points+' '+t('recovery points','件の復旧ポイント')}))} onChange={({detail})=>chooseVault(detail.selectedOption.value)}/></FormField>
      <Table loading={loading} loadingText={t('Loading recovery points','復旧ポイントを読み込み中')} items={points.rows} trackBy="arn" columnDefinitions={pointColumns}
        empty={t('No recovery points.','復旧ポイントはありません。')}
        header={<Header counter={'('+points.rows.length+(hasNext(points.tokens,points.index)?'+':'')+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||points.index===0} onClick={()=>pointsPage(points.index-1)}>{t('Previous','前へ')}</Button>
          <Button disabled={busy||!hasNext(points.tokens,points.index)} onClick={()=>pointsPage(points.index+1)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Recovery points','復旧ポイント')}</Header>}/>
      <Header variant="h3">{t('Back up a Timestream table','Timestream テーブルをバックアップ')}</Header>
      <FormField label={t('Table ARN','テーブル ARN')}><Input value={form.resource} disabled={busy} placeholder="arn:aws:timestream:us-east-1:000000000000:database/db/table/name" onChange={({detail})=>setForm(f=>({...f,resource:detail.value}))}/></FormField>
      <FormField label={t('IAM role ARN','IAM ロール ARN')} description={t('You need iam:PassRole on this role.','このロールに対する iam:PassRole が必要です。')}><Input value={form.role} disabled={busy} onChange={({detail})=>setForm(f=>({...f,role:detail.value}))}/></FormField>
      <FormField label={t('Delete after days (optional)','削除までの日数 (任意)')} constraintText={t('1 to 36500; omit to keep the recovery point until you delete it','1〜36500。省略すると削除するまで保持')}>
        <Input value={form.deleteAfterDays} disabled={busy} onChange={({detail})=>setForm(f=>({...f,deleteAfterDays:detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy||!vault||!form.resource||!form.role} onClick={backup}>{t('Start backup','バックアップを開始')}</Button>
      <Tabs activeTabId={jobs.operation} onChange={({detail})=>{if(!busy)jobsPage(detail.activeTabId,0,[])}} tabs={[{id:'ListBackupJobs',label:t('Backup jobs','バックアップジョブ')},{id:'ListRestoreJobs',label:t('Restore jobs','復元ジョブ')}]}/>
      <Table loading={loading} items={jobs.rows} trackBy="id" columnDefinitions={jobColumns} empty={t('No jobs.','ジョブはありません。')}
        header={<Header counter={'('+jobs.rows.length+(hasNext(jobs.tokens,jobs.index)?'+':'')+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||jobs.index===0} onClick={()=>jobsPage(jobs.operation,jobs.index-1,jobs.tokens)}>{t('Previous','前へ')}</Button>
          <Button disabled={busy||!hasNext(jobs.tokens,jobs.index)} onClick={()=>jobsPage(jobs.operation,jobs.index+1,jobs.tokens)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Jobs','ジョブ')}</Header>}/>
    </SpaceBetween>
    <Modal visible={!!restore} onDismiss={()=>setRestore(null)} closeAriaLabel={t('Close','閉じる')} header={t('Restore into a new table','新しいテーブルに復元')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setRestore(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={startRestore}>{t('Restore','復元')}</Button></SpaceBetween>}>
      {restore&&<SpaceBetween size="s">
        <FormField label={t('Destination database','復元先データベース')}><Input value={restore.database} onChange={({detail})=>setRestore(r=>({...r,database:detail.value}))}/></FormField>
        <FormField label={t('New table name','新しいテーブル名')} constraintText={t('2 to 256 letters, numbers, dashes, periods and underscores','2〜256 文字の英数字、ハイフン、ピリオド、アンダースコア')}><Input value={restore.table} onChange={({detail})=>setRestore(r=>({...r,table:detail.value}))}/></FormField>
        <FormField label={t('Memory store retention in hours (optional)','メモリストア保持時間 (任意)')} constraintText={t('1 to 8766; records older than this window are not restored','1〜8766。この期間より古いレコードは復元されません')}><Input value={restore.memoryHours} onChange={({detail})=>setRestore(r=>({...r,memoryHours:detail.value}))}/></FormField>
      </SpaceBetween>}
    </Modal>
    <Modal visible={!!remove} onDismiss={()=>setRemove(null)} closeAriaLabel={t('Close','閉じる')} header={t('Delete recovery point','復旧ポイントを削除')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setRemove(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={deletePoint}>{t('Delete','削除')}</Button></SpaceBetween>}>{remove}</Modal>
  </Container>;
}
