import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';

async function inventoryRequest(operation, input, signal) {
  const response = await fetch('/', {method: 'POST', credentials: 'same-origin', redirect: 'error', signal,
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'AmazonSSM.' + operation},
    body: JSON.stringify(input)});
  const result = await response.json();
  if (!response.ok) throw new Error(result.message || result.error || result.__type || String(response.status));
  return result;
}

export default function SSMInventory({scope}) {
  const {t} = useLocale();
  const [type, setType] = useState('Custom:Rack');
  const [capture, setCapture] = useState('');
  const [content, setContent] = useState('');
  const [loaded, setLoaded] = useState(null);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);

  const instance = scope.inventoryInstanceId;
  const valid = /^Custom:[A-Za-z][A-Za-z0-9_]{0,92}$/.test(type);
  async function run(operation) {
    if (pending.current || !valid) return;
    setBusy(true);
    setError('');
    setNotice('');
    const controller = new AbortController();
    pending.current = controller;
    const input = {InstanceId: instance, TypeName: type, MaxResults: 25};
    try {
      if (operation === 'put') {
        let entries;
        try { entries = JSON.parse(content); } catch { throw new Error(t('Enter a JSON array of entries.', 'エントリを JSON 配列で入力してください。')); }
        if (!Array.isArray(entries) || entries.length > 128) throw new Error(t('Enter up to 128 entries.', '128件までのエントリを入力してください。'));
        setLoaded(null);
        await inventoryRequest('PutInventory', {InstanceId: instance, Items: [
          {TypeName: type, SchemaVersion: '1.0', CaptureTime: capture, Content: entries}]}, controller.signal);
        if (controller.signal.aborted) return;
        setNotice(t('Inventory saved.', 'インベントリを保存しました。'));
      }
      if (operation === 'next') input.NextToken = loaded.NextToken;
      const page = await inventoryRequest('ListInventoryEntries', input, controller.signal);
      if (controller.signal.aborted) return;
      setLoaded({...page, Entries: operation === 'next' ? [...loaded.Entries, ...page.Entries] : page.Entries});
    } catch (failure) {
      if (!controller.signal.aborted) setError(failure.message);
    } finally {
      if (pending.current === controller) {
        pending.current = null;
        if (!controller.signal.aborted) setBusy(false);
      }
    }
  }

  const attributes = [...new Set((loaded?.Entries || []).flatMap(row => Object.keys(row)))];
  const columns = attributes.map(key => ({id: key, header: key, cell: row => row[key] ?? '—'}));
  return <SpaceBetween size="l">
    <Header variant="h1" description={instance + ' · ' + scope.region}
      actions={<Link href="/_simulator/docs/ssm-inventory.html">{t('API reference', 'API リファレンス')}</Link>}>
      {t('Custom inventory', 'カスタムインベントリ')}
    </Header>
    {error && <Alert type="error">{error}</Alert>}
    {notice && <Alert type="success">{notice}</Alert>}
    <Container><SpaceBetween size="m">
      <FormField label={t('Inventory type', 'インベントリタイプ')}><Input value={type} disabled={busy}
        onChange={({detail}) => {setType(detail.value); setLoaded(null); setNotice(''); setError('');}}/></FormField>
      <Button disabled={!valid || busy} onClick={() => run('list')}>{t('View entries', 'エントリを表示')}</Button>
    </SpaceBetween></Container>
    {loaded && <Table items={loaded.Entries} columnDefinitions={columns} wrapLines
      header={<Header description={loaded.CaptureTime}>{t('Saved entries', '保存済みエントリ')} ({loaded.Entries.length})</Header>}
      empty={t('No saved entries.', '保存済みのエントリはありません。')}
      footer={loaded.NextToken && <Button disabled={busy} onClick={() => run('next')}>{t('Load more entries', '続きを読む')}</Button>}/>}
    <Container header={<Header variant="h2">{t('Replace entries', 'エントリを置換')}</Header>}><SpaceBetween size="m">
      <FormField label={t('Capture time (UTC)', '取得日時（UTC）')}><Input value={capture} disabled={busy}
        placeholder="2026-01-15T12:00:00Z" onChange={({detail}) => setCapture(detail.value)}/></FormField>
      <FormField label={t('Entries (JSON)', 'エントリ（JSON）')}
        description={t('The submitted array replaces this type’s entries. An empty array clears them.', 'このタイプのエントリを配列で置き換えます。空の配列で消去します。')}>
        <Textarea value={content} rows={4} disabled={busy} placeholder={'[{"Rack":"North"}]'} onChange={({detail}) => setContent(detail.value)}/>
      </FormField>
      <Button variant="primary" disabled={!valid || busy || !capture || !content} onClick={() => run('put')}>
        {t('Save entries', 'エントリを保存')}
      </Button>
    </SpaceBetween></Container>
  </SpaceBetween>;
}
