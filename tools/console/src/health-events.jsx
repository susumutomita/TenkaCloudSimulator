import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {PAGE, REGION, eventRows, hasNext, loadEvent, pageRequest, parseBody, selectionLoader, statusType, storeNextToken, targetFor} from './health-events.mjs';

const emptySelection = {arn: '', detail: null, detailError: null, entities: [], entitiesError: null, loading: false};

export default function HealthEvents({request}) {
  const {t} = useLocale();
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const [listLoading,setListLoading] = useState(true);
  const [listError,setListError] = useState(null);
  const [selection,setSelection] = useState(emptySelection);
  const listController = useRef(null);
  const loader = useRef(selectionLoader());
  const live = useRef(true);
  useEffect(()=>()=>{live.current=false;listController.current?.abort();loader.current.stop();},[]);

  const call = useCallback(async (operation,input,signal)=>{
    const response = await request('/',{method:'POST',signal,redirect:'error',
      headers:{'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':REGION,'X-Amz-Target':targetFor(operation)},
      body:JSON.stringify(input)});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(body.message||body.Message||body.__type||'HTTP '+response.status);
    return body;
  },[request]);

  const loadList = useCallback(async (page,list)=>{
    listController.current?.abort();
    const controller = new AbortController();
    listController.current = controller;
    setListLoading(true);setListError(null);
    try {
      const result = await call('DescribeEvents',pageRequest(list,page,PAGE),controller.signal);
      if(!live.current||listController.current!==controller) return;
      setRows(eventRows(result));setIndex(page);setTokens(storeNextToken(list,page,result.nextToken));
    } catch(error) {
      if(live.current&&listController.current===controller&&!controller.signal.aborted) setListError(error.message);
    } finally {
      if(live.current&&listController.current===controller) setListLoading(false);
    }
  },[call]);
  useEffect(()=>{loadList(0,[]);},[loadList]);

  function select(row) {
    if(!row) {loader.current.stop();setSelection(emptySelection);return;}
    loadEvent(loader.current,row.arn,call,value=>{if(live.current)setSelection(value);});
  }
  const selected = rows.find(r=>r.arn===selection.arn);

  return <Container header={<Header variant="h2" description={t('Events are operator-supplied synthetic data, not AWS events. Only events and entities visible to this account are listed.','イベントはオペレーターが用意した合成データであり、AWS のイベントではありません。このアカウントに見えるイベントとエンティティだけを表示します。')}>{t('AWS Health events','AWS Health イベント')}</Header>}>
    <SpaceBetween size="m">
      {listError&&<Alert type="error" header={t('The events could not be listed','イベントを一覧できませんでした')}>{listError}</Alert>}
      <SelectableTable label={t('Events','イベント')} rowName={row => row.code + ' ' + row.arn}
        loading={listLoading} loadingText={t('Loading events','イベントを読み込み中')} items={rows} trackBy="arn"
        selectedItems={selected?[selected]:[]} onSelectionChange={({detail})=>select(detail.selectedItems[0])}
        empty={t('No events. The operator supplies them with --health-events-file.','イベントはありません。オペレーターが --health-events-file で用意します。')}
        header={<Header counter={'('+rows.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={listLoading} onClick={()=>loadList(index,tokens)}>{t('Refresh','更新')}</Button>
          <Button disabled={listLoading||index===0} onClick={()=>loadList(index-1,tokens)}>{t('Previous','前へ')}</Button>
          <Button disabled={listLoading||!hasNext(tokens,index)} onClick={()=>loadList(index+1,tokens)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Events','イベント')}</Header>}
        columnDefinitions={[
          {id:'code',header:t('Event type','イベントタイプ'),minWidth:260,cell:row=>row.code},
          {id:'service',header:t('Service','サービス'),minWidth:100,cell:row=>row.service},
          {id:'region',header:t('Region','リージョン'),minWidth:140,cell:row=>row.zone?row.region+' ('+row.zone+')':row.region},
          {id:'status',header:t('Status','状態'),minWidth:120,cell:row=><StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
          {id:'category',header:t('Category','カテゴリ'),minWidth:170,cell:row=>row.category},
          {id:'scope',header:t('Scope','範囲'),minWidth:170,cell:row=>row.scope},
          {id:'start',header:t('Start','開始'),minWidth:210,cell:row=>row.start},
          {id:'end',header:t('End','終了'),minWidth:210,cell:row=>row.end||'-'},
          {id:'updated',header:t('Last updated','最終更新'),minWidth:210,cell:row=>row.updated}
        ]}/>
      {selection.arn&&<SpaceBetween size="s">
        <Header variant="h3" description={<span style={{overflowWrap:'anywhere'}}>{selection.arn}</span>}>{t('Event details','イベントの詳細')}</Header>
        {selection.loading?<StatusIndicator type="loading">{t('Loading','読み込み中')}</StatusIndicator>:
          selection.detailError?<Alert type="error" header={t('The details could not be loaded','詳細を読み込めませんでした')}>{selection.detailError}</Alert>:
          selection.detail&&<KeyValuePairs columns={1} items={[
            {label:t('Description','説明'),value:selection.detail.description||'-'},
            ...selection.detail.metadata.map(([key,value])=>({label:key,value}))]}/>}
        {selection.entitiesError&&<Alert type="error" header={t('The affected entities could not be loaded','影響を受けるエンティティを読み込めませんでした')}>{selection.entitiesError}</Alert>}
        <Table loading={selection.loading} loadingText={t('Loading entities','エンティティを読み込み中')} items={selection.entities} trackBy="arn"
          empty={<Box>{t('No affected entities of this account.','このアカウントの影響を受けるエンティティはありません。')}</Box>}
          header={<Header variant="h3" counter={'('+selection.entities.length+')'}>{t('Affected entities','影響を受けるエンティティ')}</Header>}
          columnDefinitions={[
            {id:'value',header:t('Entity','エンティティ'),minWidth:200,cell:row=>row.value},
            {id:'status',header:t('Status','状態'),minWidth:130,cell:row=><StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
            {id:'account',header:t('Account','アカウント'),minWidth:140,cell:row=>row.account},
            {id:'updated',header:t('Last updated','最終更新'),minWidth:210,cell:row=>row.updated},
            {id:'arn',header:t('Entity ARN','エンティティ ARN'),minWidth:300,cell:row=>row.arn}
          ]}/>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
