import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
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
import {addColumnInput, collectPages, nextFeedback, columnRows, formatTime, parseBody, reloadAfterColumn, selectionLoader, targetFor, validName, writableTable} from './keyspaces-schema.mjs';

const idle = {key:'', loading:false, data:null, error:''};

// Each list and each detail keeps its own request and its own error.
function useSelection(load) {
  const [state,setState] = useState(idle);
  const live = useRef(true);
  const loader = useRef(load);
  loader.current = load;
  const select = useMemo(()=>selectionLoader((key,signal)=>loader.current(key,signal),next=>{if(live.current) setState(next);}),[]);
  useEffect(()=>()=>{live.current=false;select('');},[select]);
  return [state,select];
}

export default function KeyspacesSchema({region,request,onPending}) {
  const {t} = useLocale();
  const [keyspace,setKeyspace] = useState('');
  const [table,setTable] = useState('');
  const [type,setType] = useState('');
  const [name,setName] = useState('');
  const [column,setColumn] = useState({name:'',type:''});
  const [feedback,setFeedback] = useState({});
  const [busy,setBusy] = useState(false);
  // The selection as chosen, read when a write answers rather than at the click.
  const selected = useRef({keyspace:'',table:'',type:''});
  const call = useCallback(async (operation,input,signal)=>{
    const response = await request('/',{method:'POST',signal,redirect:'error',
      headers:{'Content-Type':'application/x-amz-json-1.0','X-Simulator-Region':region,'X-Amz-Target':targetFor(operation)},
      body:JSON.stringify(input)});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(body.message||body.Message||body.__type||'HTTP '+response.status);
    return body;
  },[region,request]);
  const pages = (operation,input,pick,signal)=>collectPages(token=>call(operation,{...input,...(token?{nextToken:token}:{})},signal),pick);
  const [keyspaces,loadKeyspaces] = useSelection((_,signal)=>pages('ListKeyspaces',{},r=>r.keyspaces,signal));
  const [tables,loadTables] = useSelection((key,signal)=>pages('ListTables',{keyspaceName:key},r=>r.tables,signal));
  const [types,loadTypes] = useSelection((key,signal)=>pages('ListTypes',{keyspaceName:key},r=>r.types,signal));
  const [tableDetail,loadTable] = useSelection((key,signal)=>{const [keyspaceName,tableName]=key.split('/');return call('GetTable',{keyspaceName,tableName},signal);});
  const [typeDetail,loadType] = useSelection((key,signal)=>{const [keyspaceName,typeName]=key.split('/');return call('GetType',{keyspaceName,typeName},signal);});
  useEffect(()=>{loadKeyspaces('all');},[loadKeyspaces,call]);
  function chooseKeyspace(next) {
    selected.current = {keyspace:next,table:'',type:''};
    setKeyspace(next);setTable('');setType('');setColumn({name:'',type:''});setFeedback(current=>nextFeedback(current,'column',null));
    loadTables(next);loadTypes(next);loadTable('');loadType('');
  }
  function chooseTable(next) {selected.current = {...selected.current,table:next};setTable(next);setColumn({name:'',type:''});setFeedback(current=>nextFeedback(current,'column',null));loadTable(next?keyspace+'/'+next:'');}
  function chooseType(next) {selected.current = {...selected.current,type:next};setType(next);loadType(next?keyspace+'/'+next:'');}
  useEffect(()=>{chooseKeyspace('');},[region]);
  // Each form reports its own outcome: a later success elsewhere leaves an earlier failure on screen.
  async function run(form,label,action) {
    if(busy) return;
    setBusy(true);onPending(true);setFeedback(current=>nextFeedback(current,form,null));
    try {await action();setFeedback(current=>nextFeedback(current,form,{type:'success',message:label}));}
    catch(error) {setFeedback(current=>nextFeedback(current,form,{type:'error',message:error.message}));}
    finally {setBusy(false);onPending(false);}
  }
  const keyspaceItems = keyspaces.data?.items||[];
  const tableItems = tables.data?.items||[];
  const typeItems = (types.data?.items||[]).map(typeName=>({typeName}));
  const target = writableTable(keyspace,table,tableDetail);
  const addition = target&&addColumnInput(target.keyspaceName,target.tableName,column);
  const failure = state=>state.error&&<Alert type="error">{state.error}</Alert>;
  const truncated = state=>state.data?.truncated&&<Alert type="warning">{t('Only the first pages are shown.','最初のページだけを表示しています。')}</Alert>;
  return <Container header={<Header variant="h2">{t('Keyspaces, tables and types','キースペース、テーブル、型')}</Header>}>
    <SpaceBetween size="m">
      <Alert type="info">{t('This page shows schemas and settings. Read and write rows with a CQL client on the local port of the Region.','この画面はスキーマと設定を扱います。行は、リージョンのローカルポートに CQL クライアントで接続して読み書きします。')}</Alert>
      {failure(keyspaces)}{truncated(keyspaces)}
      <SelectableTable label={t('Keyspaces','キースペース')} rowName={k => k.keyspaceName}
        variant="embedded" loading={keyspaces.loading} loadingText={t('Loading','読み込み中')} items={keyspaceItems} trackBy="keyspaceName"
        selectedItems={keyspaceItems.filter(k=>k.keyspaceName===keyspace)} onSelectionChange={({detail})=>chooseKeyspace(detail.selectedItems[0]?.keyspaceName||'')}
        header={<Header counter={'('+keyspaceItems.length+')'} actions={<Button iconName="refresh" disabled={busy||keyspaces.loading} onClick={()=>{chooseKeyspace('');loadKeyspaces('all');}}>{t('Refresh','更新')}</Button>}>{t('Keyspaces','キースペース')}</Header>}
        empty={<Box textAlign="center">{t('No keyspaces','キースペースがありません')}</Box>}
        columnDefinitions={[{id:'name',header:t('Name','名前'),cell:k=>k.keyspaceName,minWidth:160},{id:'replication',header:t('Replication','レプリケーション'),cell:k=>k.replicationStrategy,minWidth:160},
          {id:'arn',header:'ARN',cell:k=>k.resourceArn,minWidth:320}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('New keyspace name','新しいキースペース名')}><Input value={name} disabled={busy} onChange={({detail})=>setName(detail.value)}/></FormField>
        <Button variant="primary" disabled={busy||!validName(name)} onClick={()=>run('keyspace',t('Keyspace created','キースペースを作成しました'),async()=>{
          await call('CreateKeyspace',{keyspaceName:name});setName('');await loadKeyspaces('all');})}>{t('Create single-Region keyspace','単一リージョンのキースペースを作成')}</Button>
      </SpaceBetween>
      {feedback.keyspace&&<Alert type={feedback.keyspace.type}>{feedback.keyspace.message}</Alert>}
      {keyspace&&<>
        {failure(tables)}{truncated(tables)}
        <SelectableTable label={t('Tables of ','テーブル: ') + keyspace} rowName={i => i.tableName}
          variant="embedded" loading={tables.loading} loadingText={t('Loading','読み込み中')} items={tableItems} trackBy="tableName"
          selectedItems={tableItems.filter(i=>i.tableName===table)} onSelectionChange={({detail})=>chooseTable(detail.selectedItems[0]?.tableName||'')}
          header={<Header counter={'('+tableItems.length+')'}>{t('Tables of ','テーブル: ')}{keyspace}</Header>}
          empty={<Box textAlign="center">{t('No tables','テーブルがありません')}</Box>}
          columnDefinitions={[{id:'name',header:t('Name','名前'),cell:i=>i.tableName,minWidth:160},{id:'arn',header:'ARN',cell:i=>i.resourceArn,minWidth:320}]}/>
        {failure(tableDetail)}
        {tableDetail.data&&<Table variant="embedded" items={columnRows(tableDetail.data.schemaDefinition)} trackBy="name"
          header={<Header counter={'('+columnRows(tableDetail.data.schemaDefinition).length+')'}
            description={[tableDetail.data.status,tableDetail.data.capacitySpecification?.throughputMode,formatTime(tableDetail.data.creationTimestamp)].filter(Boolean).join(' / ')}>{t('Columns of ','列: ')}{tableDetail.data.tableName}</Header>}
          columnDefinitions={[{id:'name',header:t('Column','列'),cell:c=>c.name,minWidth:160},{id:'type',header:t('Type','型'),cell:c=>c.type,minWidth:200},{id:'role',header:t('Role','役割'),cell:c=>c.role,minWidth:180}]}/>}
        {target&&<SpaceBetween direction="horizontal" size="s">
          <FormField label={t('New column name','新しい列名')}><Input value={column.name} disabled={busy} onChange={({detail})=>setColumn(c=>({...c,name:detail.value}))}/></FormField>
          <FormField label={t('CQL type','CQL 型')}><Input value={column.type} disabled={busy} onChange={({detail})=>setColumn(c=>({...c,type:detail.value}))}/></FormField>
          <Button disabled={busy||!addition} onClick={()=>run('column',t('Column added','列を追加しました'),async()=>{
            await call('UpdateTable',addition);const reload=reloadAfterColumn(addition,selected.current);if(reload.table) setColumn({name:'',type:''});
            await Promise.all([reload.table&&loadTable(reload.table),reload.type&&loadType(reload.type)]);})}>{t('Add column','列を追加')}</Button>
        </SpaceBetween>}
        {feedback.column&&<Alert type={feedback.column.type}>{feedback.column.message}</Alert>}
        {failure(types)}{truncated(types)}
        <SelectableTable label={t('User-defined types of ','ユーザー定義型: ') + keyspace} rowName={i => i.typeName}
          variant="embedded" loading={types.loading} loadingText={t('Loading','読み込み中')} items={typeItems} trackBy="typeName"
          selectedItems={typeItems.filter(i=>i.typeName===type)} onSelectionChange={({detail})=>chooseType(detail.selectedItems[0]?.typeName||'')}
          header={<Header counter={'('+typeItems.length+')'}>{t('User-defined types of ','ユーザー定義型: ')}{keyspace}</Header>}
          empty={<Box textAlign="center">{t('No user-defined types','ユーザー定義型がありません')}</Box>}
          columnDefinitions={[{id:'name',header:t('Name','名前'),cell:i=>i.typeName,minWidth:200}]}/>
        {failure(typeDetail)}
        {typeDetail.data&&<Table variant="embedded" items={typeDetail.data.fieldDefinitions||[]} trackBy="name"
          header={<Header counter={'('+(typeDetail.data.fieldDefinitions||[]).length+')'}
            description={t('Used by tables: ','使用しているテーブル: ')+((typeDetail.data.directReferringTables||[]).join(', ')||'-')+' / '+t('types: ','型: ')+((typeDetail.data.directParentTypes||[]).join(', ')||'-')}>{t('Fields of ','フィールド: ')}{typeDetail.data.typeName}</Header>}
          columnDefinitions={[{id:'name',header:t('Field','フィールド'),cell:f=>f.name,minWidth:160},{id:'type',header:t('Type','型'),cell:f=>f.type,minWidth:200}]}/>}
      </>}
    </SpaceBetween>
  </Container>;
}
