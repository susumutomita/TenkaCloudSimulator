import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Table from '@cloudscape-design/components/table';
import {appFlowRunnable,appFlowRuns,appFlowStart} from './appflow-runs.mjs';

// Runs of one flow. A run copies S3 objects inside StartFlow, so the table is
// reread after it and nothing is shown that the API did not return.
export default function AppFlowRuns({request,region,detail,t,busy}) {
  const [runs,setRuns]=useState(null),[error,setError]=useState(''),[working,setWorking]=useState(false),[started,setStarted]=useState('');
  const active=useRef(null);
  const name=detail.flowName,runnable=appFlowRunnable(detail);
  function load() {
    active.current?.abort();
    const controller=new AbortController();active.current=controller;
    appFlowRuns(request,region,name,controller.signal).then(rows=>{if(!controller.signal.aborted){setRuns(rows);setError('')}})
      .catch(e=>{if(!controller.signal.aborted){setRuns([]);setError(e.message)}});
  }
  useEffect(()=>{load();return ()=>active.current?.abort()},[region,name]);
  async function start() {
    if(working)return;
    setWorking(true);setStarted('');setError('');
    try {
      const id=await appFlowStart(request,region,name);
      setStarted(id);
    } catch(e) {setError(e.message)}
    setWorking(false);
    load();
  }
  const reason={unknown:t('This flow cannot be addressed.','このフローは指定できません。'),
    trigger:t('Only OnDemand flows can be started: no scheduler exists.','オンデマンドのフローだけを開始できます。スケジューラーはありません。')}[runnable.reason];
  return <Container header={<Header variant="h2" description={t('Each run copies S3 objects between local buckets in one step. The 100 newest runs are kept.','実行は 1 回でローカルバケット間の S3 オブジェクトをコピーします。新しい 100 件の実行を保持します。')}
    actions={<Button variant="primary" loading={working} disabled={busy||!runnable.ok} disabledReason={reason} onClick={start}>{t('Start flow','フローを開始')}</Button>}>{t('Flow runs','フローの実行')}</Header>}>
    {error&&<Alert type="error">{error}</Alert>}
    {started&&<Alert type="success">{t('Started execution ','実行を開始しました: ')+started}</Alert>}
    <Table loading={runs===null} loadingText={t('Loading runs','実行を読み込み中')} items={runs||[]} trackBy="id" variant="embedded"
      empty={<Box textAlign="center" color="inherit">{t('This flow has not run.','このフローはまだ実行されていません。')}</Box>}
      columnDefinitions={[
        {id:'id',header:t('Execution ID','実行 ID'),minWidth:280,cell:r=>r.id},
        {id:'status',header:t('Status','ステータス'),minWidth:110,cell:r=>r.status},
        {id:'started',header:t('Started','開始'),minWidth:200,cell:r=>r.startedAt==null?'-':new Date(Number(r.startedAt)*1000).toISOString()},
        {id:'bytes',header:t('Bytes written','書き込みバイト数'),minWidth:130,cell:r=>r.bytes??'-'}]}/>
  </Container>;
}
