import React, {useEffect, useMemo, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {SAMPLE_QUERY, createQueries} from './athena-queries.mjs';

// Query executions of one workgroup on the native Athena API: start, list,
// open with results, and stop. The view state is kept by createQueries.
export default function AthenaQueries({region, request}) {
  const {t} = useLocale();
  const [view, setView] = useState(null);
  const queries = useMemo(() => createQueries({request, region, onChange: setView}), [request, region]);
  useEffect(() => { setView(queries.snapshot()); return () => queries.dispose(); }, [queries]);
  const [group, setGroup] = useState('primary');
  const [statement, setStatement] = useState(SAMPLE_QUERY);
  if (!view) return null;
  const {list, detail, start, stop} = view;
  const active = detail.execution && ['QUEUED', 'RUNNING'].includes(detail.execution.state);
  return <Container header={<Header variant="h2" description={t(
    'Runs SELECT statements against the built-in table SimulatorLocal.demo.sales (order_id, product, region, quantity). The workgroup must use managed query results.',
    '組み込みテーブル SimulatorLocal.demo.sales (order_id, product, region, quantity) に対して SELECT 文を実行します。ワークグループは管理されたクエリ結果を使う必要があります。')}>{t('Query executions', 'クエリ実行')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Workgroup', 'ワークグループ')}><Input value={group} onChange={({detail: d}) => setGroup(d.value)}/></FormField>
      <Button onClick={() => queries.showGroup(group)}>{t('Show query executions', 'クエリ実行を表示')}</Button>
      {view.group && <FormField label={t('SQL statement for workgroup ', 'SQL 文 (ワークグループ ') + view.group + t('', ')')}><Textarea rows={4} value={statement} disabled={start.busy} onChange={({detail: d}) => setStatement(d.value)}/></FormField>}
      {view.group && <Button variant="primary" disabled={start.busy} onClick={() => queries.start(statement)}>{t('Start query', 'クエリを開始')}</Button>}
      {start.error && <Alert type="error" header={t('The query was not started', 'クエリを開始できませんでした')}>{t(start.error, start.error)}</Alert>}
      {start.message && <Alert type="success">{t('Started query execution ', 'クエリ実行を開始しました: ') + start.message}</Alert>}
      {list.error && <Alert type="error" header={t('The query executions could not be listed', 'クエリ実行を一覧できませんでした')}>{t(list.error, list.error)}</Alert>}
      {view.group && <Table variant="embedded" items={list.items} trackBy="id" loading={list.loading} loadingText={t('Loading', '読み込み中')}
        header={<Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={list.loading} onClick={() => queries.refresh()}>{t('Refresh executions', '実行を更新')}</Button>
          <Button disabled={list.loading || list.page === 0} onClick={() => queries.previous()}>{t('Newer executions', '新しい実行')}</Button>
          <Button disabled={list.loading || !list.tokens[list.page + 1]} onClick={() => queries.next()}>{t('Older executions', '古い実行')}</Button>
        </SpaceBetween>}>{t('Query executions of ', 'クエリ実行: ') + view.group + ' (' + t('page ', 'ページ ') + (list.page + 1) + ')'}</Header>}
        empty={t('No query executions on this page.', 'このページにクエリ実行はありません。')}
        columnDefinitions={[
          {id: 'id', header: t('Query execution ID', 'クエリ実行 ID'), minWidth: 300, cell: r => <Button variant="inline-link" onClick={() => queries.open(r.id)}>{r.id}</Button>},
          {id: 'state', header: t('State', '状態'), minWidth: 120, cell: r => r.error || r.state},
          {id: 'submitted', header: t('Submitted', '送信日時'), minWidth: 220, cell: r => r.submitted},
          {id: 'query', header: t('Statement', 'SQL 文'), minWidth: 320, cell: r => <code style={{overflowWrap: 'anywhere'}}>{r.query}</code>}]}/>}
      {detail.id && <Container header={<Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={detail.loading} onClick={() => queries.open(detail.id)}>{t('Reload', '再読み込み')}</Button>
        <Button disabled={!active || stop.busy || detail.loading} onClick={() => queries.stop()}>{t('Stop query', 'クエリを停止')}</Button>
      </SpaceBetween>}>{t('Query execution ', 'クエリ実行 ') + detail.id}</Header>}>
        <SpaceBetween size="s">
          {detail.loading && <Box>{t('Loading', '読み込み中')}</Box>}
          {detail.error && <Alert type="error" header={detail.execution ? t('The query results could not be loaded', 'クエリ結果を読み込めませんでした') : t('The query execution could not be loaded', 'クエリ実行を読み込めませんでした')}>{detail.error}</Alert>}
          {stop.error && <Alert type="error" header={t('The query was not stopped', 'クエリを停止できませんでした')}>{stop.error}</Alert>}
          {detail.execution && <Box>{t('State: ', '状態: ') + detail.execution.state + (detail.execution.completed ? ' (' + detail.execution.completed + ')' : '')}</Box>}
          {detail.execution?.reason && <Alert type="warning">{detail.execution.reason}</Alert>}
          {detail.table && <Table variant="embedded" items={detail.table.rows.map((cells, index) => ({index, cells}))} trackBy="index"
            empty={t('The query returned no rows.', 'クエリは行を返しませんでした。')}
            header={<Header variant="h3" counter={'(' + detail.table.rows.length + ')'}>{t('Results', '結果')}</Header>}
            columnDefinitions={detail.table.columns.map((name, i) => ({id: name + i, header: name, minWidth: 120, cell: r => r.cells[i]}))}/>}
        </SpaceBetween>
      </Container>}
    </SpaceBetween>
  </Container>;
}
