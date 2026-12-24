import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {bigQuery, previewQuery} from './gcp-bigquery.mjs';

// Rows shows at most the first 100 rows of a table or of a result.
function Rows({title, data, empty, t}) {
  return <Table items={data.rows} wrapLines empty={<Box textAlign="center">{empty}</Box>}
    header={<Header variant="h2" counter={'(' + data.total + ')'} description={Number(data.total) > data.rows.length ? t('Showing the first ' + data.rows.length + ' rows.', '先頭の ' + data.rows.length + ' 行を表示しています。') : undefined}>{title}</Header>}
    columnDefinitions={data.schema.fields.map((field, column) => ({id: field.name, header: field.name, minWidth: 140,
      cell: row => row[column] === null ? <Box color="text-status-inactive">null</Box> : row[column]}))}/>;
}

export default function GCPBigQueryView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => bigQuery(request, capability), [request, capability]);
  const [datasets, setDatasets] = useState([]), [dataset, setDataset] = useState(''), [tables, setTables] = useState([]), [table, setTable] = useState(null);
  const [query, setQuery] = useState('SELECT 1 AS number'), [result, setResult] = useState(null);
  const [busy, setBusy] = useState({}), [error, setError] = useState({});
  const pending = useRef({});

  // The explorer and the query each run one action at a time; a newer one of
  // the same kind replaces it, and its late result is dropped.
  async function perform(kind, action) {
    pending.current[kind]?.abort();
    const handle = new AbortController(); pending.current[kind] = handle;
    const latest = () => pending.current[kind] === handle;
    const mark = (set, value) => set(all => ({...all, [kind]: value}));
    mark(setBusy, true); mark(setError, '');
    try {
      const show = await action(handle.signal);
      if (latest()) show();
    } catch (cause) {
      if (latest()) mark(setError, cause.message);
    } finally { if (latest()) mark(setBusy, false); }
  }
  const browse = wanted => perform('explorer', async signal => {
    const found = await api.datasets(signal);
    const chosen = found.includes(wanted) ? wanted : found[0] || '';
    const inside = chosen ? await api.tables(chosen, signal) : [];
    return () => { setDatasets(found); setDataset(chosen); setTables(inside); setTable(null); };
  });
  const open = id => perform('explorer', async signal => {
    const found = await api.table(dataset, id, signal);
    return () => setTable(found);
  });
  const run = () => perform('query', async signal => {
    setResult(null);
    const found = await api.query(query, signal);
    return () => setResult(found);
  });
  useEffect(() => {
    setBusy({}); setError({}); browse('');
    return () => { Object.values(pending.current).forEach(handle => handle.abort()); pending.current = {}; };
  }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('Queries run a subset of GoogleSQL SELECT over the tables stored in this simulator. Create datasets, tables and rows with the API.', 'このシミュレーターに保存されたテーブルに対し、GoogleSQL の SELECT の一部を実行します。データセット、テーブル、行は API で作成します。')}>BigQuery</Header>}>
    <SpaceBetween size="l">
      {['query', 'explorer'].filter(kind => error[kind]).map(kind => <Alert key={kind} type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error[kind]}</Alert>)}
      <Container header={<Header variant="h2" actions={<Button variant="primary" loading={busy.query} disabled={!query.trim()} onClick={run}>{t('Run', '実行')}</Button>}>{t('Query editor', 'クエリ エディタ')}</Header>}>
        <FormField label={t('GoogleSQL query', 'GoogleSQL クエリ')} description={t('Name a table as dataset.table.', 'テーブルは dataset.table の形で指定します。')} controlId="gcp-bigquery-query" stretch>
          <Textarea value={query} rows={6} spellcheck={false} onChange={event => setQuery(event.detail.value)}/>
        </FormField>
      </Container>
      {result && <SpaceBetween size="xs">
        <Rows title={t('Query results', 'クエリ結果')} data={result} empty={t('There is no data to display.', '表示するデータはありません。')} t={t}/>
        <Box color="text-body-secondary">{t('Bytes processed: ', '処理されたバイト数: ') + result.bytes}</Box>
      </SpaceBetween>}
      <Table items={tables} loading={busy.explorer && !table} loadingText={t('Loading tables', 'テーブルを読み込み中')}
        columnDefinitions={[
          {id: 'table', header: t('Table', 'テーブル'), minWidth: 180, cell: id => <Button variant="inline-link" onClick={() => open(id)}>{id}</Button>},
          {id: 'query', header: t('Query', 'クエリ'), cell: id => <Button variant="inline-link" ariaLabel={t('Query ' + id, id + ' をクエリ')} onClick={() => setQuery(previewQuery(dataset, id))}>{t('Use in editor', 'エディタで使用')}</Button>}]}
        filter={<FormField label={t('Dataset', 'データセット')} controlId="gcp-bigquery-dataset">
          <Select selectedOption={dataset ? {value: dataset, label: dataset} : null} options={datasets.map(value => ({value, label: value}))} disabled={busy.explorer}
            placeholder={t('No datasets', 'データセットはありません')} onChange={event => browse(event.detail.selectedOption.value)}/>
        </FormField>}
        header={<Header variant="h2" counter={'(' + tables.length + ')'} actions={<Button iconName="refresh" disabled={busy.explorer} onClick={() => browse(dataset)}>{t('Refresh', '更新')}</Button>}>{t('Explorer', 'エクスプローラ')}</Header>}
        empty={<Box textAlign="center">{dataset ? t('No tables in this dataset.', 'このデータセットにテーブルはありません。') : t('No datasets.', 'データセットはありません。')}</Box>}/>
      {table && <SpaceBetween size="l">
        <Table items={table.schema.fields} trackBy="name" wrapLines header={<Header variant="h2">{table.dataset + '.' + table.id + ' · ' + t('Schema', 'スキーマ')}</Header>} columnDefinitions={[
          {id: 'name', header: t('Field name', 'フィールド名'), minWidth: 180, cell: field => field.name},
          {id: 'type', header: t('Type', '型'), cell: field => field.type},
          {id: 'mode', header: t('Mode', 'モード'), cell: field => field.mode},
          {id: 'description', header: t('Description', '説明'), cell: field => field.description || '—'}]}/>
        <Rows title={t('Preview', 'プレビュー')} data={table} empty={t('This table has no rows.', 'このテーブルに行はありません。')} t={t}/>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
