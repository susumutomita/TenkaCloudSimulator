import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Tabs from '@cloudscape-design/components/tabs';
import Textarea from '@cloudscape-design/components/textarea';

const typeName = 'AWS::SSM::Parameter';
const operations = ['ListResources','GetResource','CreateResource','UpdateResource','DeleteResource',
  'ListResourceRequests','GetResourceRequestStatus','CancelResourceRequest'];
const statuses = ['PENDING','IN_PROGRESS','SUCCESS','FAILED','CANCEL_IN_PROGRESS','CANCEL_COMPLETE'];
const pending = status => ['PENDING','IN_PROGRESS','CANCEL_IN_PROGRESS'].includes(status);

export function cloudControlAvailable(service) {
  return service?.model === 'cloudcontrol' && service.targetPrefix === 'CloudApiService' &&
    service.protocol === 'json' && service.jsonVersion === '1.0' &&
    operations.every(op => service.operations?.includes(op));
}

export function parameterMutation(operation, name, value, token) {
  const input = {TypeName:typeName, ClientToken:token};
  if (operation === 'CreateResource') return {...input, DesiredState:JSON.stringify({Name:name, Type:'String', Value:value})};
  if (operation === 'UpdateResource') return {...input, Identifier:name, PatchDocument:JSON.stringify([{op:'replace',path:'/Value',value}])};
  if (operation === 'DeleteResource') return {...input, Identifier:name};
  throw Error('Unknown parameter operation.');
}

export function readParameter(result, name) {
  const resource = result.ResourceDescription;
  if (result.TypeName !== typeName || resource?.Identifier !== name || typeof resource.Properties !== 'string')
    throw Error('Invalid Cloud Control resource response.');
  const data = JSON.parse(resource.Properties);
  if (data?.Name !== name || data.Type !== 'String' || typeof data.Value !== 'string')
    throw Error('Invalid SSM String parameter response.');
  return {name, value:data.Value};
}

export function readProgress(result, token) {
  const event = result.ProgressEvent;
  if (event?.TypeName !== typeName || !event.RequestToken || typeof event.RequestToken !== 'string' ||
      (token && event.RequestToken !== token) || !statuses.includes(event.OperationStatus) ||
      !['CREATE','UPDATE','DELETE'].includes(event.Operation))
    throw Error('Invalid Cloud Control progress event.');
  return event;
}

export default function CloudControl({request,region,beginWrite,t}) {
  const [tab,setTab] = useState('resources');
  const [cursor,setCursor] = useState('');
  const [version,setVersion] = useState(0);
  const [rows,setRows] = useState([]), [next,setNext] = useState('');
  const [listError,setListError] = useState(''), [loading,setLoading] = useState(true);
  const [detail,setDetail] = useState(null), [event,setEvent] = useState(null);
  const [form,setForm] = useState(null), [retry,setRetry] = useState(null);
  const [busy,setBusy] = useState(false), [error,setError] = useState('');
  const active = useRef(null), poll = useRef(null), inFlight = useRef(null);

  const api = useCallback(async (operation,input,signal) => {
    const response = await request('/', {method:'POST', signal, headers:{
      'X-Amz-Target':'CloudApiService.'+operation, 'X-Simulator-Region':region,
      'Content-Type':'application/x-amz-json-1.0'}, body:JSON.stringify(input)});
    return response.json();
  }, [request,region]);

  useEffect(() => {
    setDetail(null); setEvent(null); setError(''); setForm(null); setRetry(null); setCursor('');
    return () => {active.current?.abort(); poll.current?.abort(); inFlight.current?.abort();};
  }, [api]);

  useEffect(() => {
    const controller = new AbortController();
    setRows([]); setNext(''); setListError(''); setLoading(true);
    const resources = tab === 'resources';
    const input = resources ? {TypeName:typeName} : {};
    if (cursor) input.NextToken = cursor;
    api(resources ? 'ListResources' : 'ListResourceRequests', input, controller.signal).then(response => {
      if (controller.signal.aborted) return;
      const entries = resources ? response.ResourceDescriptions : response.ResourceRequestStatusSummaries;
      if (!Array.isArray(entries) || (resources && response.TypeName !== typeName) ||
          entries.some(item => resources ? typeof item.Identifier !== 'string' || !item.Identifier :
            typeof item.RequestToken !== 'string' || !item.RequestToken) ||
          (response.NextToken !== undefined && (typeof response.NextToken !== 'string' || !response.NextToken || response.NextToken === cursor)))
        throw Error('Invalid Cloud Control list response.');
      setRows(entries); setNext(response.NextToken || '');
    }).catch(e => {if (!controller.signal.aborted) setListError(e.message);})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [api,tab,cursor,version]);

  function refresh() {setCursor(''); setVersion(v => v+1);}
  function changeTab(id) {
    active.current?.abort(); poll.current?.abort(); setError(''); setDetail(null); setCursor(''); setRows([]); setNext(''); setTab(id);
  }
  async function inspect(name) {
    active.current?.abort();
    const controller = new AbortController(); active.current = controller;
    setError(''); setDetail(null);
    try {
      const row = readParameter(await api('GetResource',{TypeName:typeName,Identifier:name},controller.signal),name);
      if (!controller.signal.aborted) setDetail(row);
    } catch (e) {if (!controller.signal.aborted) setError(e.message);}
  }
  const refreshEvent = useCallback(async token => {
    poll.current?.abort();
    const controller = new AbortController(); poll.current = controller;
    try {
      const observed = readProgress(await api('GetResourceRequestStatus',{RequestToken:token},controller.signal),token);
      if (!controller.signal.aborted) {setEvent(observed); setError('');}
    } catch (e) {if (!controller.signal.aborted) setError(e.message);}
  }, [api]);
  useEffect(() => {
    if (tab !== 'requests' || !event || !pending(event.OperationStatus) || error || busy) return;
    const timer = setTimeout(() => refreshEvent(event.RequestToken), 1000);
    return () => clearTimeout(timer);
  }, [tab,event,error,busy,refreshEvent]);

  async function send(command) {
    if (inFlight.current) return;
    const release = beginWrite();
    if (!release) return;
    const controller = new AbortController(); inFlight.current = controller;
    active.current?.abort(); poll.current?.abort(); setBusy(true); setError('');
    try {
      const result = await api(command.operation,command.input,controller.signal);
      const current = readProgress(result,command.operation === 'CancelResourceRequest' ? command.input.RequestToken : undefined);
      if (controller.signal.aborted) return;
      setRetry(null); setForm(null); setDetail(null); setEvent(current); setTab('requests'); refresh();
      await refreshEvent(current.RequestToken);
    } catch (e) {
      if (!controller.signal.aborted) {setError(e.message); setForm(null); setRetry(command);}
    } finally {
      if (inFlight.current === controller) inFlight.current = null;
      if (!controller.signal.aborted) setBusy(false);
      release();
    }
  }
  function openForm(operation) {
    setRetry(null); setError('');
    setForm({operation,name:operation === 'CreateResource' ? '' : detail.name,
      value:operation === 'UpdateResource' ? detail.value : ''});
  }
  const create = form?.operation === 'CreateResource', remove = form?.operation === 'DeleteResource';
  const title = create ? t('Create parameter','パラメータを作成') : remove ? t('Delete parameter','パラメータを削除') : t('Edit value','値を編集');
  const showEvent = row => {setError(''); setEvent(null); refreshEvent(row.RequestToken);};
  const switchTable = tab === 'resources';
  const refreshButton = <Button iconName="refresh" ariaLabel={t('Refresh list','一覧を更新')} disabled={busy} onClick={refresh}/>;
  return <SpaceBetween size="l">
    <Header variant="h1" description={typeName}>{t('AWS Cloud Control API','AWS Cloud Control API')}</Header>
    {error && <Alert type="error" action={retry && <Button disabled={busy} onClick={() => send(retry)}>{t('Retry request','同じリクエストを再送')}</Button>}>{error}</Alert>}
    <Tabs activeTabId={tab} onChange={e => changeTab(e.detail.activeTabId)} tabs={[
      {id:'resources',label:t('Resources','リソース'),disabled:busy},
      {id:'requests',label:t('Resource requests','リソースリクエスト'),disabled:busy},
    ]}/>
    {listError && <Alert type="error">{listError}</Alert>}
    <Table items={rows} loading={loading} loadingText={t('Loading','読み込み中')}
      trackBy={switchTable ? 'Identifier' : 'RequestToken'}
      header={<Header variant="h2" actions={<SpaceBetween size="xs" direction="horizontal">
        {refreshButton}{switchTable && <Button variant="primary" disabled={busy} onClick={() => openForm('CreateResource')}>{t('Create parameter','パラメータを作成')}</Button>}
      </SpaceBetween>}>{switchTable ? t('SSM parameters','SSM パラメータ') : t('Request history','リクエスト履歴')}</Header>}
      empty={<Box>{switchTable ? t('No parameters','パラメータがありません') : t('No requests','リクエストがありません')}</Box>}
      columnDefinitions={switchTable ? [
        {id:'name',header:t('Identifier','識別子'),cell:r => <Button variant="inline-link" disabled={busy} onClick={() => inspect(r.Identifier)}>{r.Identifier}</Button>},
      ] : [
        {id:'identifier',header:t('Identifier','識別子'),cell:r => r.Identifier || '—'},
        {id:'operation',header:t('Operation','操作'),cell:r => r.Operation},
        {id:'status',header:t('Status','状態'),cell:r => r.OperationStatus},
        {id:'token',header:t('Request token','リクエストトークン'),cell:r => <Button variant="inline-link" disabled={busy} onClick={() => showEvent(r)}>{r.RequestToken}</Button>},
      ]}
      footer={next && <Button disabled={busy} onClick={() => setCursor(next)}>{t('Next page','次のページ')}</Button>}/>
    {switchTable && detail && <Container header={<Header variant="h2" actions={<SpaceBetween size="xs" direction="horizontal">
      <Button disabled={busy} onClick={() => openForm('UpdateResource')}>{t('Edit value','値を編集')}</Button>
      <Button disabled={busy} onClick={() => openForm('DeleteResource')}>{t('Delete parameter','パラメータを削除')}</Button>
    </SpaceBetween>}>{detail.name}</Header>}>
      <KeyValuePairs items={[{label:t('Value','値'),value:<span style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere'}}>{detail.value}</span>}]}/>
    </Container>}
    {!switchTable && event && <Container header={<Header variant="h2" actions={<SpaceBetween size="xs" direction="horizontal">
      <Button disabled={busy} onClick={() => refreshEvent(event.RequestToken)}>{t('Refresh status','状態を更新')}</Button>
      {['PENDING','IN_PROGRESS'].includes(event.OperationStatus) && <Button disabled={busy} onClick={() =>
        send({operation:'CancelResourceRequest',input:{RequestToken:event.RequestToken}})}>{t('Cancel request','リクエストを取り消す')}</Button>}
    </SpaceBetween>}>{t('Request details','リクエスト詳細')}</Header>}>
      <KeyValuePairs items={[
        {label:t('Request token','リクエストトークン'),value:event.RequestToken},
        {label:t('Operation','操作'),value:event.Operation},
        {label:t('Status','状態'),value:event.OperationStatus},
        {label:t('Identifier','識別子'),value:event.Identifier || '—'},
        ...(event.ErrorCode ? [{label:t('Error code','エラーコード'),value:event.ErrorCode}] : []),
        ...(event.StatusMessage ? [{label:t('Status message','状態メッセージ'),value:event.StatusMessage}] : []),
      ]}/>
    </Container>}
    {form && <Modal visible header={title} closeAriaLabel={t('Close form','フォームを閉じる')} onDismiss={() => {if (!busy) setForm(null);}}
      footer={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy} onClick={() => setForm(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" loading={busy} disabled={!form.name.trim() || (!remove && !form.value)}
          onClick={() => send({operation:form.operation,input:parameterMutation(form.operation,form.name,form.value,crypto.randomUUID())})}>
          {remove ? t('Confirm deletion','削除を確定') : create ? t('Create','作成') : t('Save changes','変更を保存')}
        </Button>
      </SpaceBetween>}>
      <SpaceBetween size="m">
        {create ? <FormField label={t('Name','名前')} controlId="cloud-control-name">
          <Input value={form.name} disabled={busy} onChange={e => setForm({...form,name:e.detail.value})}/>
        </FormField> : <Box>{form.name}</Box>}
        {!remove && <FormField label={t('Value','値')} controlId="cloud-control-value">
          <Textarea value={form.value} disabled={busy} onChange={e => setForm({...form,value:e.detail.value})}/>
        </FormField>}
      </SpaceBetween>
    </Modal>}
  </SpaceBetween>;
}
