import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {currentToken, dmsCall, dmsPage, endpointRow, firstPager, instanceRow, latestOnly, nextPager, previousPager, replicationRow, startInput, startTypes, tableRow, taskRow} from './dms-replication.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// One paged Describe list with its own loading and error state. A selectable
// list reports the selected row again after every reload, so the detail
// below always shows the stored state of the same resource.
function DmsList({t, region, request, operation, member, toRow, title, columns, revision, selected, onSelect}) {
  const [pager, setPager] = useState(firstPager());
  const [items, setItems] = useState([]), [next, setNext] = useState(undefined);
  const [error, setError] = useState(''), [loading, setLoading] = useState(true);
  const tickets = useRef(latestOnly());
  const chosen = useRef(selected);
  chosen.current = selected;
  useEffect(() => {
    const controller = new AbortController();
    const current = tickets.current.begin();
    setLoading(true); setError('');
    dmsPage(request, region, operation, member, currentToken(pager), controller.signal).then(page => {
      if (controller.signal.aborted || !current()) return;
      const rows = page.items.map(toRow);
      setItems(rows); setNext(page.marker);
      // Keep a selection that is on another page; refresh it when this page holds it.
      const fresh = onSelect && chosen.current ? rows.find(row => row.id === chosen.current) : undefined;
      if (fresh) onSelect(fresh);
    }).catch(cause => { if (!controller.signal.aborted && current()) setError(cause.message); })
      .finally(() => { if (!controller.signal.aborted && current()) setLoading(false); });
    return () => controller.abort();
  }, [request, region, operation, member, pager, revision]);
  return <SpaceBetween size="xs">
    {error && <Alert type="error">{error}</Alert>}
    <SelectableTable label={title} rowName={item => item.name} selectable={!!onSelect} loading={loading} loadingText={t('Loading', '読み込み中')} items={items} trackBy="id"
      selectedItems={items.filter(item => item.id === selected)} onSelectionChange={({detail}) => onSelect(detail.selectedItems[0] ?? null)}
      empty={t('None', 'ありません')}
      header={<Header variant="h3" counter={'(' + items.length + (next ? '+' : '') + ')'} description={<code>{operation}</code>} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={pager.index === 0 || loading} onClick={() => setPager(previousPager(pager))}>{t('Previous', '前へ')}</Button>
        <Button disabled={!next || loading} onClick={() => setPager(nextPager(pager, next))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{title}</Header>}
      columnDefinitions={columns}/>
  </SpaceBetween>;
}

// The table statistics and the start action of one task or serverless
// replication. The parent mounts it with key={row.id}: a new selection is a
// new instance, so an earlier load is aborted and never shown for another
// resource, and Start always sends this instance's ARN.
function DmsDetail({t, kind, row, region, request, onStarted, onPending}) {
  const options = startTypes(kind, row.ran);
  const [type, setType] = useState(options[0]);
  const [pager, setPager] = useState(firstPager());
  const [items, setItems] = useState([]), [next, setNext] = useState(undefined);
  const [loadError, setLoadError] = useState(''), [startError, setStartError] = useState(''), [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => { if (!options.includes(type)) setType(options[0]); }, [row.ran]);
  const operation = kind === 'task' ? 'DescribeTableStatistics' : 'DescribeReplicationTableStatistics';
  const member = kind === 'task' ? 'TableStatistics' : 'ReplicationTableStatistics';
  const scope = kind === 'task' ? {ReplicationTaskArn: row.id} : {ReplicationConfigArn: row.id};
  useEffect(() => {
    const controller = new AbortController();
    setLoadError('');
    dmsPage(request, region, operation, member, currentToken(pager), controller.signal, scope).then(page => {
      if (controller.signal.aborted) return;
      setItems(page.items.map(tableRow)); setNext(page.marker);
    }).catch(cause => { if (!controller.signal.aborted) setLoadError(cause.message); });
    return () => controller.abort();
  }, [request, region, row.id, pager, revision]);
  async function start() {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setStartError(''); setNotice('');
    try {
      const output = await dmsCall(request, region, kind === 'task' ? 'StartReplicationTask' : 'StartReplication', startInput(kind, row.id, type), controller.signal);
      if (controller.signal.aborted) return;
      const result = kind === 'task' ? taskRow(output.ReplicationTask ?? {}) : replicationRow(output.Replication ?? {});
      setNotice(result.status + (result.stop ? ' - ' + result.stop : '') + (result.failure ? ' - ' + result.failure : ''));
      setPager(firstPager()); setRevision(value => value + 1); onStarted();
    } catch (cause) { if (!controller.signal.aborted) setStartError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  return <SpaceBetween size="s">
    <Header variant="h3" description={row.status + (row.stop ? ' - ' + row.stop : '')}>{exact(row.name)}</Header>
    {row.failure && <Alert type="warning">{row.failure}</Alert>}
    {startError && <Alert type="error">{startError}</Alert>}
    {notice && <Alert type="success">{t('Full load finished: ', 'フルロードが終了しました: ') + notice}</Alert>}
    <SpaceBetween direction="horizontal" size="xs">
      <FormField label={t('Start type', '開始タイプ')}><Select selectedOption={{value: type, label: type}} disabled={busy}
        options={options.map(value => ({value, label: value}))} onChange={({detail}) => setType(detail.selectedOption.value)}/></FormField>
      <Button variant="primary" disabled={busy} onClick={start}>{t('Run full load', 'フルロードを実行')}</Button>
    </SpaceBetween>
    {loadError && <Alert type="error">{loadError}</Alert>}
    <Table items={items} trackBy="id" empty={t('No table has been loaded yet', 'まだテーブルは読み込まれていません')}
      header={<Header variant="h3" counter={'(' + items.length + (next ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={pager.index === 0} onClick={() => setPager(previousPager(pager))}>{t('Previous', '前へ')}</Button>
        <Button disabled={!next} onClick={() => setPager(nextPager(pager, next))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Table statistics', 'テーブル統計')}</Header>}
      columnDefinitions={[
        {id: 'schema', header: t('Schema', 'スキーマ'), minWidth: 100, cell: item => item.schema},
        {id: 'table', header: t('Table', 'テーブル'), minWidth: 120, cell: item => item.table},
        {id: 'state', header: t('State', '状態'), minWidth: 150, cell: item => item.state},
        {id: 'rows', header: t('Full load rows', 'フルロード行数'), minWidth: 120, cell: item => item.rows},
        {id: 'ended', header: t('Finished', '完了日時'), minWidth: 200, cell: item => item.ended}]}/>
  </SpaceBetween>;
}

// Replication instances, S3 endpoints, replication tasks and DMS Serverless
// replications. A full load copies CSV rows between two local S3 buckets with
// each endpoint's service access role; no database is contacted.
export default function DmsReplication({region, request, onPending}) {
  const {t} = useLocale();
  const [revision, setRevision] = useState(0);
  const [task, setTask] = useState(null), [replication, setReplication] = useState(null);
  const common = {t, region, request, revision};
  const status = {id: 'status', header: t('Status', '状態'), minWidth: 110, cell: item => item.status};
  return <Container header={<Header variant="h2" description={t('A full load reads CSV objects of an S3 source endpoint and writes LOAD00000001.csv per table to an S3 target endpoint; only Amazon S3 endpoints and full-load migrations are served.',
    'フルロードは S3 ソースエンドポイントの CSV オブジェクトを読み、テーブルごとに LOAD00000001.csv を S3 ターゲットエンドポイントへ書き込みます。Amazon S3 エンドポイントとフルロード移行だけを扱います。')}
    actions={<Button iconName="refresh" ariaLabel={t('Refresh', '更新')} onClick={() => setRevision(value => value + 1)}/>}>
    {t('Database Migration Service', 'Database Migration Service')}</Header>}>
    <SpaceBetween size="l">
      <DmsList {...common} operation="DescribeReplicationInstances" member="ReplicationInstances" toRow={instanceRow} title={t('Replication instances', 'レプリケーションインスタンス')}
        columns={[{id: 'name', header: t('Identifier', '識別子'), minWidth: 140, cell: item => item.name}, status,
          {id: 'class', header: t('Class', 'クラス'), minWidth: 120, cell: item => item.klass}, {id: 'version', header: t('Engine version', 'エンジンバージョン'), minWidth: 120, cell: item => item.version}]}/>
      <DmsList {...common} operation="DescribeEndpoints" member="Endpoints" toRow={endpointRow} title={t('Endpoints', 'エンドポイント')}
        columns={[{id: 'name', header: t('Identifier', '識別子'), minWidth: 140, cell: item => item.name}, {id: 'type', header: t('Type', '種類'), minWidth: 90, cell: item => item.type},
          {id: 'location', header: t('Location', '場所'), minWidth: 220, cell: item => exact(item.location)}, {id: 'role', header: t('Service access role', 'サービスアクセスロール'), minWidth: 220, cell: item => exact(item.role)}, status]}/>
      <DmsList {...common} operation="DescribeReplicationTasks" member="ReplicationTasks" toRow={taskRow} title={t('Replication tasks', 'レプリケーションタスク')}
        selected={task?.id} onSelect={setTask}
        columns={[{id: 'name', header: t('Identifier', '識別子'), minWidth: 140, cell: item => item.name}, status,
          {id: 'progress', header: t('Full load', 'フルロード'), minWidth: 100, cell: item => item.progress},
          {id: 'tables', header: t('Tables loaded / errored', '読み込み済み / エラーのテーブル'), minWidth: 170, cell: item => item.loaded + ' / ' + item.errored}]}/>
      {task && <DmsDetail key={task.id} t={t} kind="task" row={task} region={region} request={request} onPending={onPending} onStarted={() => setRevision(value => value + 1)}/>}
      <DmsList {...common} operation="DescribeReplications" member="Replications" toRow={replicationRow} title={t('Serverless replications', 'サーバーレスレプリケーション')}
        selected={replication?.id} onSelect={setReplication}
        columns={[{id: 'name', header: t('Configuration', '設定'), minWidth: 140, cell: item => item.name}, status,
          {id: 'progress', header: t('Full load', 'フルロード'), minWidth: 100, cell: item => item.progress},
          {id: 'tables', header: t('Tables loaded / errored', '読み込み済み / エラーのテーブル'), minWidth: 170, cell: item => item.loaded + ' / ' + item.errored}]}/>
      {replication && <DmsDetail key={replication.id} t={t} kind="replication" row={replication} region={region} request={request} onPending={onPending} onStarted={() => setRevision(value => value + 1)}/>}
    </SpaceBetween>
  </Container>;
}
