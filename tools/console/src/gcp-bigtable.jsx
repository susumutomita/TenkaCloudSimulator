import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {bigtable, lastPart, pageRows, ruleText} from './gcp-bigtable.mjs';

const noTable = {tableId: '', family: 'data', versions: '1'};
const noCell = {key: '', family: '', qualifier: '', value: ''};

export default function GCPBigtableView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => bigtable(request, capability), [request, capability]);
  const newInstance = {id: '', displayName: '', clusterId: '', zone: capability.zones[0]};
  // page is the list, the create form, an instance or a table.
  const [page, setPage] = useState('list'), [instances, setInstances] = useState([]), [detail, setDetail] = useState(null);
  const [form, setForm] = useState(newInstance), [table, setTable] = useState(noTable), [cell, setCell] = useState(noCell);
  const [prefix, setPrefix] = useState(''), [removing, setRemoving] = useState(false);
  const [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError('');
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) { show(); setRemoving(false); }
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  const list = change => perform(async signal => {
    await change?.(signal);
    const found = await api.list(signal);
    return () => { setInstances(found); setPage('list'); setDetail(null); };
  });
  const openInstance = (name, change) => perform(async signal => {
    await change?.(signal);
    const found = await api.instance(name, signal);
    return () => { setDetail(found); setPage('instance'); setTable(noTable); };
  });
  const openTable = (name, start = '', change) => perform(async signal => {
    await change?.(signal);
    const found = await api.table(name, start, signal);
    return () => {
      const families = Object.keys(found.table.columnFamilies ?? {});
      setDetail(found); setPage('table'); setPrefix(start);
      setCell(current => ({...noCell, family: families.includes(current.family) ? current.family : families[0] ?? ''}));
    };
  });
  useEffect(() => { list(); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(() => list()), [shell, api]);

  const name = page === 'table' ? detail.table.name : detail?.instance?.name;
  const parent = name?.split('/tables/')[0];
  const field = (value, change, key, label, extra = {}) => <FormField label={label} controlId={'gcp-bigtable-' + key}>
    <Input value={value[key]} disabled={loading} onChange={event => change(current => ({...current, [key]: event.detail.value}))} {...extra}/></FormField>;
  const choice = (value, change, key, label, values) => <FormField label={label} controlId={'gcp-bigtable-' + key}>
    <Select selectedOption={value[key] ? {value: value[key], label: value[key]} : null} options={values.map(one => ({value: one, label: one}))} disabled={loading}
      onChange={event => change(current => ({...current, [key]: event.detail.selectedOption.value}))}/></FormField>;
  const row = (submit, ready, label, fields) => <form onSubmit={event => { event.preventDefault(); submit(); }}>
    <SpaceBetween direction="horizontal" size="s" alignItems="end">{fields}<Button formAction="submit" disabled={loading || !ready}>{label}</Button></SpaceBetween></form>;
  const refresh = <Button iconName="refresh" disabled={loading} onClick={() => page === 'table' ? openTable(name, prefix) : page === 'instance' ? openInstance(name) : list()}>{t('Refresh', '更新')}</Button>;
  const removal = (label, question, disabled, confirm) => <SpaceBetween size="l">
    <SpaceBetween direction="horizontal" size="s">
      <Button disabled={loading} onClick={() => page === 'table' ? openInstance(parent) : list()}>{page === 'table' ? t('Back to the instance', 'インスタンスに戻る') : t('Back to instances', 'インスタンス一覧に戻る')}</Button>
      {refresh}<Button disabled={loading || disabled} onClick={() => setRemoving(true)}>{label}</Button></SpaceBetween>
    {removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(false)} header={question}
      action={<Button disabled={loading} onClick={confirm}>{t('Confirm deletion', '削除を確認')}</Button>}/>}</SpaceBetween>;

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('Tables hold real rows. Instances and clusters are configuration: no node runs and nothing is replicated. The gRPC client libraries of Bigtable and the cbt tool do not connect; use the REST API.', 'テーブルには実際に行を保存します。インスタンスとクラスタは設定だけで、ノードは動作せず、レプリケーションも行いません。Bigtable の gRPC クライアントライブラリと cbt ツールは接続できません。REST API を使ってください。')}>
    {page === 'list' ? t('Instances', 'インスタンス') : page === 'create' ? t('Create instance', 'インスタンスを作成') : lastPart(name)}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {page === 'list' && <Table items={instances} trackBy="name" loading={loading} loadingText={t('Loading instances', 'インスタンスを読み込み中')} columnDefinitions={[
        {id: 'name', header: t('Instance ID', 'インスタンス ID'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => openInstance(item.name)}>{lastPart(item.name)}</Button>},
        {id: 'display', header: t('Display name', '表示名'), cell: item => item.displayName},
        {id: 'edition', header: t('Edition', 'エディション'), cell: item => item.edition},
        {id: 'created', header: t('Created', '作成日時'), minWidth: 230, cell: item => item.createTime}]}
        header={<Header variant="h2" counter={'(' + instances.length + ')'} actions={<SpaceBetween direction="horizontal" size="s">{refresh}
          <Button variant="primary" disabled={loading} onClick={() => { setForm(newInstance); setError(''); setPage('create'); }}>{t('Create instance', 'インスタンスを作成')}</Button></SpaceBetween>}>{t('Instances', 'インスタンス')}</Header>}
        empty={<Box textAlign="center">{t('No instances.', 'インスタンスはありません。')}</Box>}/>}
      {page === 'create' && <form onSubmit={event => { event.preventDefault(); openInstance('projects/' + capability.project + '/instances/' + form.id, signal => api.createInstance(form, signal)); }}>
        <Form actions={<SpaceBetween direction="horizontal" size="s"><Button formAction="none" disabled={loading} onClick={() => list()}>{t('Back to instances', 'インスタンス一覧に戻る')}</Button>
          <Button variant="primary" formAction="submit" loading={loading} disabled={!form.id || !form.displayName || !form.clusterId}>{t('Create', '作成')}</Button></SpaceBetween>}>
          <Container><SpaceBetween size="m">
            {field(form, setForm, 'id', t('Instance ID', 'インスタンス ID'))}
            {field(form, setForm, 'displayName', t('Display name', '表示名'))}
            {field(form, setForm, 'clusterId', t('Cluster ID', 'クラスタ ID'))}
            {choice(form, setForm, 'zone', t('Zone', 'ゾーン'), capability.zones)}
          </SpaceBetween></Container>
        </Form>
      </form>}
      {page === 'instance' && <SpaceBetween size="l">
        {removal(t('Delete instance', 'インスタンスを削除'), t('Delete this instance with its tables and rows?', 'このインスタンスをテーブルと行とともに削除しますか？'), false, () => list(signal => api.remove(name, signal)))}
        <Table items={detail.tables} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('Table ID', 'テーブル ID'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => openTable(item.name)}>{lastPart(item.name)}</Button>}]}
          header={<Header variant="h2" counter={'(' + detail.tables.length + ')'}>{t('Tables', 'テーブル')}</Header>}
          footer={row(() => openInstance(name, signal => api.createTable(name, table, signal)), table.tableId && table.family, t('Create table', 'テーブルを作成'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {field(table, setTable, 'tableId', t('Table ID', 'テーブル ID'))}{field(table, setTable, 'family', t('Column family', '列ファミリー'))}
            {field(table, setTable, 'versions', t('Versions to keep (empty: all)', '保持するバージョン数（空欄はすべて）'), {type: 'number', inputMode: 'numeric'})}</SpaceBetween>)}
          empty={<Box textAlign="center">{t('No tables.', 'テーブルはありません。')}</Box>}/>
        <Table items={detail.clusters} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('Cluster ID', 'クラスタ ID'), minWidth: 180, cell: item => lastPart(item.name)}, {id: 'zone', header: t('Zone', 'ゾーン'), cell: item => lastPart(item.location)},
          {id: 'nodes', header: t('Requested nodes', '要求したノード数'), cell: item => item.serveNodes ?? (item.clusterConfig ? t('Autoscaling', '自動スケーリング') : '—')},
          {id: 'storage', header: t('Storage type', 'ストレージの種類'), cell: item => item.defaultStorageType}]}
          header={<Header variant="h2" description={t('Stored configuration. No node runs.', '保存した設定です。ノードは動作しません。')}>{t('Clusters', 'クラスタ')}</Header>}/>
        <Table items={detail.profiles} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('App profile ID', 'アプリ プロファイル ID'), minWidth: 180, cell: item => lastPart(item.name)},
          {id: 'routing', header: t('Routing', 'ルーティング'), cell: item => item.singleClusterRouting?.clusterId ?? t('Any cluster', '任意のクラスタ')},
          {id: 'transactions', header: t('Single-row transactions', '単一行トランザクション'), cell: item => item.singleClusterRouting?.allowTransactionalWrites ? t('Allowed', '許可') : t('Not allowed', '不許可')}]}
          header={<Header variant="h2">{t('App profiles', 'アプリ プロファイル')}</Header>}/>
      </SpaceBetween>}
      {page === 'table' && <SpaceBetween size="l">
        {removal(t('Delete table', 'テーブルを削除'), t('Delete this table with its rows?', 'このテーブルを行とともに削除しますか？'), detail.table.deletionProtection, () => openInstance(parent, signal => api.remove(name, signal)))}
        <Container header={<Header variant="h2" description={t('Garbage collection rules. Cells that a rule selects are never returned here; Bigtable can still return them for about a week.', 'ガベージ コレクションのルールです。ここではルールに該当するセルを返しません。実際の Bigtable は 1 週間程度返すことがあります。')}>{t('Column families', '列ファミリー')}</Header>}>
          <KeyValuePairs columns={4} items={Object.entries(detail.table.columnFamilies ?? {}).map(([family, {gcRule}]) => ({label: family, value: ruleText(gcRule)}))}/></Container>
        <Table items={detail.cells} trackBy="id" wrapLines loading={loading} loadingText={t('Reading rows', '行を読み込み中')} columnDefinitions={[
          {id: 'key', header: t('Row key', '行キー'), minWidth: 180, cell: item => item.key}, {id: 'column', header: t('Column', '列'), cell: item => item.column},
          {id: 'value', header: t('Value', '値'), cell: item => item.value}, {id: 'time', header: t('Timestamp', 'タイムスタンプ'), minWidth: 230, cell: item => item.time},
          {id: 'delete', header: t('Action', '操作'), cell: item => <Button variant="inline-link" disabled={loading} ariaLabel={t('Delete row', '行を削除') + ' ' + item.key}
            onClick={() => openTable(name, prefix, signal => api.deleteRow(name, item.row, signal))}>{t('Delete row', '行を削除')}</Button>}]}
          header={<Header variant="h2" description={detail.more ? t('The first ' + pageRows + ' rows. Use a prefix to see others.', '先頭の ' + pageRows + ' 行です。ほかの行は接頭辞で絞り込んでください。') : t('The newest cell of each column. Bytes that are not readable text are in hexadecimal.', '各列の最新のセルです。文字として読めないバイト列は 16 進数で示します。')}>{t('Rows', '行')}</Header>}
          filter={row(() => openTable(name, prefix), true, t('Read rows', '行を読み取る'), <FormField label={t('Row key prefix', '行キーの接頭辞')} controlId="gcp-bigtable-prefix">
            <Input value={prefix} disabled={loading} onChange={event => setPrefix(event.detail.value)}/></FormField>)}
          footer={row(() => openTable(name, prefix, signal => api.setCell(name, cell, signal)), cell.key && cell.family, t('Write cell', 'セルを書き込む'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {field(cell, setCell, 'key', t('Row key', '行キー'))}{choice(cell, setCell, 'family', t('Column family', '列ファミリー'), Object.keys(detail.table.columnFamilies ?? {}))}
            {field(cell, setCell, 'qualifier', t('Column qualifier', '列修飾子'))}{field(cell, setCell, 'value', t('Value', '値'))}</SpaceBetween>)}
          empty={detail.refusal ? <Alert type="error" header={t('The rows were not read. Try a row key prefix.', '行を読み取れませんでした。行キーの接頭辞で絞り込んでください。')}>{detail.refusal}</Alert>
            : <Box textAlign="center">{t('No rows.', '行はありません。')}</Box>}/>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
