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
import {useLocale} from './i18n.jsx';
import {REGION, SERVICE, hasNext, offeringOptions, pageRequest, parseBody, planRows, purchaseInput, statusType, storeNextToken} from './savings-plans.mjs';

const PAGE = 10;

export default function SavingsPlans({request,onPending}) {
  const {t} = useLocale();
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const [loading,setLoading] = useState(true);
  const [options,setOptions] = useState([]);
  const [offeringError,setOfferingError] = useState(null);
  const [selected,setSelected] = useState(null);
  const [commitment,setCommitment] = useState('');
  const [upfront,setUpfront] = useState('');
  const [start,setStart] = useState('');
  const [feedback,setFeedback] = useState(null);
  const [confirm,setConfirm] = useState(null);
  const [busy,setBusy] = useState(false);
  const active = useRef(null);
  const alive = useRef(true);
  useEffect(()=>()=>{alive.current=false;if(active.current){active.current.abort();onPending(false);}},[]);

  async function call(operation,input,controller) {
    const response = await request('/'+operation,{method:'POST',signal:controller.signal,
      headers:{'Content-Type':'application/json','X-Simulator-Service':SERVICE,'X-Simulator-Region':REGION},body:JSON.stringify(input)});
    const result = parseBody(await response.text());
    if(!response.ok) throw Error(result.message||'HTTP '+response.status);
    return result;
  }
  async function run(work) {
    if(active.current) return;
    const controller = new AbortController();
    active.current=controller;setBusy(true);onPending(true);
    try {await work(controller);}
    catch(error) {if(alive.current&&active.current===controller)setFeedback({type:'error',message:error.message});}
    finally {if(active.current===controller){active.current=null;if(alive.current){setBusy(false);setLoading(false);}onPending(false);}}
  }
  function load(page,list) {
    return run(async controller=>{
      const result = await call('DescribeSavingsPlans',pageRequest(list,page,PAGE),controller);
      if(active.current!==controller) return;
      setRows(planRows(result));setIndex(page);setTokens(storeNextToken(list,page,result.nextToken));
    });
  }
  async function loadOfferings(controller) {
    const pages=[];let token;
    do {
      const result = await call('DescribeSavingsPlansOfferings',token?{nextToken:token}:{},controller);
      pages.push(result);token=result.nextToken;
    } while(token);
    if(active.current===controller) setOptions(offeringOptions(pages));
  }
  // The plans are listed even when the offerings cannot be, and that failure is
  // shown on the offering field rather than as the panel's error.
  useEffect(()=>{run(async controller=>{
    try {await loadOfferings(controller);}
    catch(error) {if(controller.signal.aborted) throw error;if(alive.current&&active.current===controller)setOfferingError(error.message);}
    const result=await call('DescribeSavingsPlans',pageRequest([],0,PAGE),controller);
    if(active.current===controller){setRows(planRows(result));setTokens(storeNextToken([],0,result.nextToken));}});},[]);

  function purchase() {
    // The upfront field is shown only for Partial Upfront; a value typed there
    // before another offering was chosen is not part of the purchase.
    const partial = selected?.offering.paymentOption==='Partial Upfront';
    const built = purchaseInput({offering:selected?.offering,commitment,upfront:partial?upfront:'',purchaseTime:start});
    if(built.error) {setFeedback({type:'error',message:t('Check the '+built.error+' value.',built.error+' の値を確認してください。')});return;}
    setFeedback(null);
    run(async controller=>{
      const result = await call('CreateSavingsPlan',built.input,controller);
      setFeedback({type:'success',message:t('Purchase recorded: ','購入を記録しました: ')+result.savingsPlanId});
      const list = await call('DescribeSavingsPlans',pageRequest([],0,PAGE),controller);
      if(active.current===controller){setRows(planRows(list));setIndex(0);setTokens(storeNextToken([],0,list.nextToken));}
    });
  }
  function change() {
    const {action,row} = confirm;
    setConfirm(null);setFeedback(null);
    run(async controller=>{
      await call(action==='return'?'ReturnSavingsPlan':'DeleteQueuedSavingsPlan',{savingsPlanId:row.id},controller);
      setFeedback({type:'success',message:action==='return'?t('Plan returned.','プランを返品しました。'):t('Queued purchase deleted.','予約購入を削除しました。')});
      const list = await call('DescribeSavingsPlans',pageRequest(tokens,index,PAGE),controller);
      if(active.current===controller){setRows(planRows(list));setTokens(storeNextToken(tokens,index,list.nextToken));}
    });
  }
  return <Container header={<Header variant="h2" description={t('Offerings are operator-supplied synthetic data, not AWS prices. No payment is made.','オファリングはオペレーターが用意した合成データであり、AWS の価格ではありません。支払いは発生しません。')}>{t('Savings Plans','Savings Plans')}</Header>}>
    <SpaceBetween size="m">
      {feedback&&<Alert type={feedback.type} dismissible onDismiss={()=>setFeedback(null)}>{feedback.message}</Alert>}
      <Table loading={loading} loadingText={t('Loading plans','プランを読み込み中')} items={rows} trackBy="id"
        empty={t('No Savings Plans.','Savings Plans はありません。')}
        header={<Header counter={'('+rows.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||index===0} onClick={()=>load(index-1,tokens)}>{t('Previous','前へ')}</Button>
          <Button disabled={busy||!hasNext(tokens,index)} onClick={()=>load(index+1,tokens)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Plans','プラン')}</Header>}
        columnDefinitions={[
          {id:'id',header:t('Plan ID','プラン ID'),minWidth:280,cell:row=>row.id},
          {id:'state',header:t('State','状態'),minWidth:120,cell:row=><StatusIndicator type={statusType(row.state)}>{row.state}</StatusIndicator>},
          {id:'type',header:t('Type','種類'),minWidth:120,cell:row=>row.type},
          {id:'payment',header:t('Payment option','支払いオプション'),minWidth:150,cell:row=>row.payment},
          {id:'commitment',header:t('Commitment','コミットメント'),minWidth:140,cell:row=>row.commitment},
          {id:'start',header:t('Start','開始'),minWidth:200,cell:row=>row.start},
          {id:'end',header:t('End','終了'),minWidth:200,cell:row=>row.end},
          {id:'actions',header:t('Actions','操作'),minWidth:220,cell:row=><SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy||!row.returnable} onClick={()=>setConfirm({action:'return',row})}>{t('Return','返品')}</Button>
            <Button disabled={busy||!row.deletable} onClick={()=>setConfirm({action:'delete',row})}>{t('Delete queued','予約を削除')}</Button></SpaceBetween>}
        ]}/>
      <Header variant="h3">{t('Record a purchase','購入を記録')}</Header>
      <FormField label={t('Offering','オファリング')} description={options.length===0&&!loading&&!offeringError?t('The operator supplied no offerings, so no plan can be purchased.','オペレーターがオファリングを用意していないため、購入できません。'):undefined}
        errorText={offeringError?t('The offerings could not be loaded: ','オファリングを読み込めませんでした: ')+offeringError:undefined}>
        <Select selectedOption={selected} options={options} disabled={busy||options.length===0} placeholder={t('Choose an offering','オファリングを選択')}
          onChange={({detail})=>setSelected(detail.selectedOption)}/></FormField>
      <FormField label={t('Hourly commitment','時間あたりのコミットメント')} constraintText={t('0.001 to 1,000,000, at most five decimals','0.001〜1,000,000、小数は最大 5 桁')}>
        <Input value={commitment} disabled={busy} onChange={({detail})=>setCommitment(detail.value)}/></FormField>
      {selected?.offering.paymentOption==='Partial Upfront'&&<FormField label={t('Upfront payment','前払い額')} constraintText={t('A whole number, 50 to 99 percent of the total value','整数。総額の 50〜99%')}>
        <Input value={upfront} disabled={busy} onChange={({detail})=>setUpfront(detail.value)}/></FormField>}
      <FormField label={t('Start time (optional)','開始時刻 (任意)')} constraintText={t('UTC, for example 2026-11-08T00:00:00Z; omit to purchase now','UTC。例: 2026-11-08T00:00:00Z。省略すると今すぐ購入')}>
        <Input value={start} disabled={busy} onChange={({detail})=>setStart(detail.value)}/></FormField>
      <Button variant="primary" disabled={busy||!selected||!commitment} onClick={purchase}>{t('Record purchase','購入を記録')}</Button>
    </SpaceBetween>
    <Modal visible={!!confirm} onDismiss={()=>setConfirm(null)} closeAriaLabel={t('Close','閉じる')}
      header={confirm?.action==='return'?t('Return Savings Plan','Savings Plan を返品'):t('Delete queued purchase','予約購入を削除')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setConfirm(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={change}>{confirm?.action==='return'?t('Return','返品'):t('Delete','削除')}</Button></SpaceBetween>}>
      {confirm&&confirm.row.id}
    </Modal>
  </Container>;
}
