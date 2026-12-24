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
import {REGION, SERVICE, cancelPath, cancellable, changeSetRows, collectPages, createInput, listChangeSetsInput, listEntitiesInput, parseBody, productRows, titleProblem} from './marketplace-catalog.mjs';

// Each list keeps its own rows, error and request; a later success elsewhere
// never hides an earlier failure of a list.
function useList(load) {
  const [state,setState] = useState({rows:[],truncated:false,error:'',loading:true});
  const active = useRef(null);
  const refresh = useCallback(async ()=>{
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setState(s=>({...s,loading:true}));
    try {
      const page = await load(controller.signal);
      if(active.current===controller) setState({rows:page.items,truncated:page.truncated,error:'',loading:false});
    } catch(error) {
      if(active.current===controller&&!controller.signal.aborted) setState(s=>({...s,error:error.message,loading:false}));
    }
  },[load]);
  useEffect(()=>{refresh();return ()=>active.current?.abort();},[refresh]);
  return [state,refresh];
}

export default function MarketplaceCatalog({request,onPending}) {
  const {t} = useLocale();
  const [title,setTitle] = useState('');
  const [selected,setSelected] = useState(null);
  const [feedback,setFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const live = useRef(true);
  useEffect(()=>()=>{live.current=false;},[]);
  const call = useCallback(async (path,init,signal)=>{
    const response = await request(path,{...init,signal,redirect:'error',
      headers:{'Content-Type':'application/json','X-Simulator-Service':SERVICE,'X-Simulator-Region':REGION}});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(body.message||body.Message||'HTTP '+response.status);
    return body;
  },[request]);
  const post = useCallback((operation,input,signal)=>call('/'+operation,{method:'POST',body:JSON.stringify(input)},signal),[call]);
  const loadProducts = useCallback(async signal=>{
    const page = await collectPages(token=>post('ListEntities',listEntitiesInput(token),signal),r=>r.EntitySummaryList);
    return {items:productRows(page.items),truncated:page.truncated};
  },[post]);
  const loadChangeSets = useCallback(async signal=>{
    const page = await collectPages(token=>post('ListChangeSets',listChangeSetsInput(token),signal),r=>r.ChangeSetSummaryList);
    return {items:changeSetRows(page.items),truncated:page.truncated};
  },[post]);
  const [products,refreshProducts] = useList(loadProducts);
  const [changeSets,refreshChangeSets] = useList(loadChangeSets);
  const current = changeSets.rows.find(r=>r.id===selected) || null;
  async function run(label,action) {
    if(busy) return;
    setBusy(true);onPending(true);setFeedback(null);
    try {await action();if(live.current) setFeedback({type:'success',message:label});}
    catch(error) {if(live.current) setFeedback({type:'error',message:error.message});}
    finally {if(live.current) setBusy(false);onPending(false);}
  }
  function refreshAll() {refreshProducts();refreshChangeSets();}
  const problem = titleProblem(title);
  const truncated = <Box variant="small">{t('Only the first 50 pages are shown.','最初の 50 ページだけを表示しています。')}</Box>;
  return <Container header={<Header variant="h2" description={t('SaaS product drafts in the AWSMarketplace catalog (us-east-1). A change set is applied when its preparation window ends.','AWSMarketplace カタログ（us-east-1）の SaaS 製品の下書きです。変更セットは準備期間の終了時に適用されます。')}
    actions={<Button iconName="refresh" disabled={busy} onClick={refreshAll}>{t('Refresh','更新')}</Button>}>{t('Marketplace catalog','Marketplace カタログ')}</Header>}>
    <SpaceBetween size="m">
      <Table variant="embedded" loading={products.loading} loadingText={t('Loading','読み込み中')} items={products.rows} trackBy="id"
        header={<Header counter={'('+products.rows.length+')'}>{t('SaaS products','SaaS 製品')}</Header>}
        empty={<Box textAlign="center">{t('No products','製品がありません')}</Box>}
        columnDefinitions={[{id:'id',header:t('Entity ID','エンティティ ID'),cell:r=>r.id,minWidth:180},{id:'title',header:t('Title','タイトル'),cell:r=>r.title,minWidth:160},
          {id:'visibility',header:t('Visibility','可視性'),cell:r=>r.visibility,minWidth:110},{id:'modified',header:t('Last modified','最終更新'),cell:r=>r.modified,minWidth:200}]}/>
      {products.truncated&&truncated}
      {products.error&&<Alert type="error" header={t('Products could not be listed','製品を一覧表示できませんでした')}>{products.error}</Alert>}
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Product title (optional, up to 72 characters)','製品タイトル（任意、72 文字以内）')} errorText={problem&&t('Use at most 72 characters without control characters.','制御文字を含まない 72 文字以内で入力してください。')}>
          <Input value={title} disabled={busy} onChange={({detail})=>setTitle(detail.value)}/></FormField>
        <Button variant="primary" disabled={busy||!!problem} onClick={()=>run(t('Change set started','変更セットを開始しました'),async()=>{
          await post('StartChangeSet',createInput(title));setTitle('');refreshChangeSets();})}>{t('Create product','製品を作成')}</Button>
      </SpaceBetween>
      <SelectableTable label={t('Change sets','変更セット')} rowName={r => r.id}
        variant="embedded" loading={changeSets.loading} loadingText={t('Loading','読み込み中')} items={changeSets.rows} trackBy="id"
        selectedItems={current?[current]:[]} onSelectionChange={({detail})=>setSelected(detail.selectedItems[0]?.id||null)}
        header={<Header counter={'('+changeSets.rows.length+')'} actions={<Button disabled={busy||!cancellable(current)} onClick={()=>run(t('Change set cancelled','変更セットを取り消しました'),async()=>{
          await call(cancelPath(current.id),{method:'PATCH'});refreshChangeSets();})}>{t('Cancel change set','変更セットを取り消す')}</Button>}>{t('Change sets','変更セット')}</Header>}
        empty={<Box textAlign="center">{t('No change sets','変更セットがありません')}</Box>}
        columnDefinitions={[{id:'id',header:t('Change set ID','変更セット ID'),cell:r=>r.id,minWidth:220},{id:'status',header:t('Status','ステータス'),cell:r=>r.status+(r.failure?' / '+r.failure:''),minWidth:150},
          {id:'entities',header:t('Entities','エンティティ'),cell:r=>r.entities,minWidth:180},{id:'started',header:t('Started','開始'),cell:r=>r.started,minWidth:200},
          {id:'ended',header:t('Ended','終了'),cell:r=>r.ended,minWidth:200}]}/>
      {changeSets.truncated&&truncated}
      {changeSets.error&&<Alert type="error" header={t('Change sets could not be listed','変更セットを一覧表示できませんでした')}>{changeSets.error}</Alert>}
      {feedback&&<Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
