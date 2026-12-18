import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {PAGE, SERVICE, TARGET, failure, findingType, hasNext, pageRequest, parseBody, recommendationRows, statusType, storeNextToken, updatedText} from './compute-optimizer.mjs';

// The panel is mounted with key={region}: another Region is another instance,
// and unmounting aborts whatever this one still has in flight.
export default function ComputeOptimizer({region,request}) {
  const {t} = useLocale();
  // The enrollment section and the recommendation list each keep their own
  // error and their own request, so neither hides the other's failure.
  const [status,setStatus] = useState(null);
  const [statusError,setStatusError] = useState(null);
  const [writeError,setWriteError] = useState(null);
  const [saving,setSaving] = useState(false);
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const [listError,setListError] = useState(null);
  const [optInRequired,setOptInRequired] = useState(false);
  const [listing,setListing] = useState(true);
  const statusCall = useRef(null);
  const listCall = useRef(null);
  const writeCall = useRef(null);
  const alive = useRef(true);
  useEffect(()=>()=>{alive.current=false;for(const call of [statusCall,listCall,writeCall]) if(call.current) call.current.abort();},[]);

  async function call(operation,input,controller) {
    const response = await request('/',{method:'POST',signal:controller.signal,
      headers:{'Content-Type':'application/x-amz-json-1.0','X-Amz-Target':TARGET+'.'+operation,'X-Simulator-Service':SERVICE,'X-Simulator-Region':region},body:JSON.stringify(input)});
    const body = parseBody(await response.text());
    if(!response.ok) throw Object.assign(Error(failure(response.status,body).message),failure(response.status,body));
    return body;
  }
  // A newer request of the same section replaces the older one, whose answer is dropped.
  function begin(slot) {
    if(slot.current) slot.current.abort();
    const controller = new AbortController();
    slot.current = controller;
    return controller;
  }
  const current = (slot,controller)=>alive.current&&slot.current===controller;

  async function loadStatus() {
    const controller = begin(statusCall);
    try {
      const result = await call('GetEnrollmentStatus',{},controller);
      if(current(statusCall,controller)){setStatus(result);setStatusError(null);}
    } catch(error) {
      if(current(statusCall,controller)){setStatus(null);setStatusError(error.message);}
    }
  }
  async function loadPage(page,list) {
    const controller = begin(listCall);
    setListing(true);
    try {
      const result = await call('GetEC2InstanceRecommendations',pageRequest(list,page,PAGE),controller);
      if(!current(listCall,controller)) return;
      setRows(recommendationRows(result));setIndex(page);setTokens(storeNextToken(list,page,result.nextToken));setListError(null);setOptInRequired(false);
    } catch(error) {
      if(!current(listCall,controller)) return;
      setRows([]);setIndex(0);setTokens([]);
      if(error.code==='OptInRequiredException'){setOptInRequired(true);setListError(null);}
      else {setOptInRequired(false);setListError(error.message);}
    } finally {
      if(current(listCall,controller)) setListing(false);
    }
  }
  // Reads the stored status and the first page again; the only way out of a
  // failed GetEnrollmentStatus, after which neither write button can be used.
  function reload() {loadStatus();loadPage(0,[]);}
  useEffect(()=>{reload();},[]);

  async function update(next) {
    if(writeCall.current) return;
    const controller = new AbortController();
    writeCall.current = controller;
    setSaving(true);setWriteError(null);
    try {
      await call('UpdateEnrollmentStatus',{status:next},controller);
    } catch(error) {
      if(alive.current) setWriteError(error.message);
    } finally {
      writeCall.current = null;
      if(alive.current) setSaving(false);
    }
    // The stored status is read again after a success and after a failure.
    if(alive.current) reload();
  }
  const active = status?.status==='Active';
  return <Container header={<Header variant="h2" description={t('Recommendations are operator-supplied synthetic data, not AWS findings. The simulator analyzes no resource.','推奨事項はオペレーターが用意した合成データであり、AWS の分析結果ではありません。シミュレーターはリソースを分析しません。')}>{t('Compute Optimizer','Compute Optimizer')}</Header>}>
    <SpaceBetween size="m">
      <Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" disabled={saving} onClick={reload}>{t('Reload','再読み込み')}</Button>
        <Button disabled={saving||!status||active} onClick={()=>update('Active')}>{t('Opt in','オプトイン')}</Button>
        <Button disabled={saving||!status||!active} onClick={()=>update('Inactive')}>{t('Opt out','オプトアウト')}</Button></SpaceBetween>}>{t('Enrollment in ','登録状況: ')+region}</Header>
      {statusError&&<Alert type="error" header={t('The enrollment status could not be loaded','登録状況を読み込めませんでした')}>{statusError}</Alert>}
      {writeError&&<Alert type="error" header={t('The enrollment status was not changed','登録状況は変更されませんでした')} dismissible onDismiss={()=>setWriteError(null)}>{writeError}</Alert>}
      {status&&<KeyValuePairs columns={2} items={[
        {label:t('Status','状態'),value:<StatusIndicator type={statusType(status.status)}>{status.status}</StatusIndicator>},
        {label:t('Last updated (UTC)','最終更新 (UTC)'),value:updatedText(status)||t('Never','なし')}]}/>}
      {listError&&<Alert type="error" header={t('The recommendations could not be loaded','推奨事項を読み込めませんでした')}>{listError}</Alert>}
      {optInRequired&&<Alert type="info">{t('This Region is not opted in. Opt in to list its recommendations.','このリージョンはオプトインされていません。推奨事項を表示するにはオプトインしてください。')}</Alert>}
      <Table loading={listing} loadingText={t('Loading recommendations','推奨事項を読み込み中')} items={rows} trackBy="arn"
        empty={t('No EC2 instance recommendations.','EC2 インスタンスの推奨事項はありません。')}
        header={<Header counter={'('+rows.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={listing||index===0} onClick={()=>loadPage(index-1,tokens)}>{t('Previous','前へ')}</Button>
          <Button disabled={listing||!hasNext(tokens,index)} onClick={()=>loadPage(index+1,tokens)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('EC2 instance recommendations','EC2 インスタンスの推奨事項')}</Header>}
        columnDefinitions={[
          {id:'id',header:t('Instance','インスタンス'),minWidth:200,cell:row=>row.id},
          {id:'name',header:t('Name','名前'),minWidth:140,cell:row=>row.name},
          {id:'finding',header:t('Finding','検出結果'),minWidth:170,cell:row=><StatusIndicator type={findingType(row.finding)}>{row.finding}</StatusIndicator>},
          {id:'reasons',header:t('Finding reasons','検出理由'),minWidth:240,cell:row=>row.reasons},
          {id:'type',header:t('Current type','現在のタイプ'),minWidth:140,cell:row=>row.type},
          {id:'recommended',header:t('Top option','第 1 候補'),minWidth:140,cell:row=>row.recommended},
          {id:'risk',header:t('Performance risk','パフォーマンスリスク'),minWidth:160,cell:row=>row.risk},
          {id:'cpu',header:t('Maximum CPU (%)','最大 CPU (%)'),minWidth:150,cell:row=>row.cpu},
          {id:'lookBack',header:t('Look-back days','分析日数'),minWidth:140,cell:row=>row.lookBack}
        ]}/>
    </SpaceBetween>
  </Container>;
}
