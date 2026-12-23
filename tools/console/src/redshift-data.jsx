import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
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
import {collectPages, executeInput, executeProblem, formatTime, latestOnly, listInput, loadDetail, parseBody, statementRows, targetFor} from './redshift-data.mjs';

export const redshiftDataOperations = ['ExecuteStatement', 'DescribeStatement', 'GetStatementResult', 'ListStatements'];
const emptyForm = {cluster:'', database:'dev', dbUser:'', name:'', sql:'SELECT 1'};

export default function RedshiftStatements({region,request,onPending}) {
  const {t} = useLocale();
  const [form,setForm] = useState(emptyForm);
  const [statements,setStatements] = useState([]);
  const [truncated,setTruncated] = useState(false);
  const [listError,setListError] = useState('');
  const [loading,setLoading] = useState(false);
  const [selected,setSelected] = useState('');
  const [detail,setDetail] = useState(null);
  const [detailError,setDetailError] = useState('');
  const [runFeedback,setRunFeedback] = useState(null);
  const [busy,setBusy] = useState(false);
  const live = useRef(true);
  const lists = useRef(latestOnly());
  const details = useRef(latestOnly());
  const controller = useRef(null);
  const call = useCallback(async (operation,input,signal)=>{
    const response = await request('/',{method:'POST',signal,redirect:'error',
      headers:{'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':region,'X-Amz-Target':targetFor(operation)},
      body:JSON.stringify(input)});
    const body = parseBody(await response.text());
    if(!response.ok) throw Error(body.Message||body.message||body.__type||'HTTP '+response.status);
    return body;
  },[region,request]);
  useEffect(()=>()=>{live.current=false;controller.current?.abort();},[]);
  const loadList = useCallback(async ()=>{
    const ticket = lists.current.begin();
    const current = ()=>live.current&&lists.current.current(ticket);
    setLoading(true);setListError('');
    try {
      const page = await collectPages(token=>call('ListStatements',listInput(token)),r=>r.Statements);
      if(current()) {setStatements(statementRows(page.items));setTruncated(page.truncated);}
    } catch(error) {if(current()) setListError(error.message);}
    finally {if(current()) setLoading(false);}
  },[call]);
  useEffect(()=>{loadList();},[loadList]);
  // Selecting a statement aborts the load of the previous one and clears its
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
      const loaded = await loadDetail(call,id,abort.signal);
      if(current()) setDetail({id,...loaded});
    } catch(error) {if(current()&&error.name!=='AbortError') setDetailError(error.message);}
  },[call]);
  async function runStatement() {
    if(busy) return;
    setBusy(true);onPending(true);setRunFeedback(null);
    try {
      const out = await call('ExecuteStatement',executeInput(form));
      if(live.current) setRunFeedback({type:'success',message:t('Statement submitted: ','ステートメントを送信しました: ')+out.Id});
      await loadList();
      if(live.current) await select(out.Id);
    } catch(error) {if(live.current) setRunFeedback({type:'error',message:error.message});}
    finally {if(live.current) setBusy(false);onPending(false);}
  }
  const problem = executeProblem(form);
  const shown = detail&&detail.id===selected ? detail : null;
  const field = (key,en,ja,hint)=><FormField key={key} label={t(en,ja)} description={hint}
    errorText={form[key]&&problem===key?t('Invalid value','値が正しくありません'):''}>
    <Input value={form[key]} disabled={busy} onChange={({detail})=>setForm(current=>({...current,[key]:detail.value}))}/></FormField>;
  return <Container header={<Header variant="h2" description={t('Runs SELECT statements of integer literals on a simulated cluster and shows their stored results.','シミュレートしたクラスターで整数リテラルの SELECT 文を実行し、保存された結果を表示します。')}>{t('SQL statements (Data API)','SQL ステートメント (Data API)')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        {field('cluster','Cluster identifier','クラスター識別子')}
        {field('database','Database','データベース')}
        {field('dbUser','Database user','データベースユーザー')}
        {field('name','Statement name (optional)','ステートメント名（任意）')}
      </SpaceBetween>
      <FormField label="SQL" errorText={problem==='sql'?t('Invalid value','値が正しくありません'):''}>
        <Textarea value={form.sql} rows={3} disabled={busy} onChange={({detail})=>setForm(current=>({...current,sql:detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy||!!problem} onClick={runStatement}>{t('Run statement','ステートメントを実行')}</Button>
      {runFeedback&&<Alert type={runFeedback.type}>{runFeedback.message}</Alert>}
      {listError&&<Alert type="error" header={t('Statements could not be listed','ステートメントを一覧できませんでした')}>{listError}</Alert>}
      {truncated&&<Alert type="warning">{t('Only the first 5000 statements are shown.','最初の 5000 件のステートメントだけを表示しています。')}</Alert>}
      <SelectableTable label={t('Statements','ステートメント')} rowName={s => s.name + ' ' + s.id}
        variant="embedded" loading={loading} loadingText={t('Loading','読み込み中')} items={statements} trackBy="id"
        selectedItems={statements.filter(s=>s.id===selected)} onSelectionChange={({detail})=>select(detail.selectedItems[0]?.id||'')}
        header={<Header counter={'('+statements.length+')'} actions={<Button iconName="refresh" disabled={busy||loading} onClick={loadList}>{t('Refresh','更新')}</Button>}>{t('Statements','ステートメント')}</Header>}
        empty={<Box textAlign="center">{t('No statements in the last 24 hours','過去 24 時間のステートメントはありません')}</Box>}
        columnDefinitions={[{id:'id',header:'ID',cell:s=>s.id,minWidth:300},{id:'name',header:t('Name','名前'),cell:s=>s.name,minWidth:120},
          {id:'status',header:t('Status','ステータス'),cell:s=>s.status,minWidth:110},{id:'created',header:t('Created','作成日時'),cell:s=>formatTime(s.created),minWidth:200},
          {id:'query',header:'SQL',cell:s=>s.query,minWidth:200}]}/>
      {detailError&&<Alert type="error" header={t('Statement could not be loaded','ステートメントを読み込めませんでした')}>{detailError}</Alert>}
      {shown&&<SpaceBetween size="s">
        <KeyValuePairs columns={3} items={[{label:t('Status','ステータス'),value:shown.description.Status},
          {label:t('Cluster','クラスター'),value:shown.description.ClusterIdentifier},{label:t('Database','データベース'),value:shown.description.Database},
          {label:t('Database user','データベースユーザー'),value:shown.description.DbUser},{label:t('Result rows','結果の行数'),value:String(shown.description.ResultRows)},
          {label:t('Error','エラー'),value:shown.description.Error||'-'}]}/>
        {shown.table&&<Table variant="embedded" items={shown.table.rows} trackBy="key" header={<Header>{t('Result','結果')}</Header>}
          columnDefinitions={shown.table.columns.map(c=>({id:c.id,header:c.name+' ('+c.type+')',cell:row=>row[c.id],minWidth:120}))}/>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
