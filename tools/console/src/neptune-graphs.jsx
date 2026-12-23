import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {cellText, collectPages, fetchPage, formatTime, graphBody, nextPage, resultColumns, runQuery, send, latestOnly, validMemory, validName} from './neptune-graphs.mjs';

const blank = {name: '', memory: '16', protection: true};

// Neptune Analytics graphs, their snapshots and openCypher queries. Each
// section keeps its own error. Choosing another graph aborts the loads and the
// query of the previous one and clears its detail; while a write runs the
// choice cannot change, so a write never mixes two graphs.
export default function NeptuneGraphs({region, request, onPending}) {
  const {t} = useLocale();
  const [graphs, setGraphs] = useState([]);
  const [tokens, setTokens] = useState(['']);
  const [page, setPage] = useState(0);
  const [next, setNext] = useState('');
  const [listError, setListError] = useState('');
  const [chosen, setChosen] = useState(null);
  const [detail, setDetail] = useState(null);
  const [snapshots, setSnapshots] = useState([]);
  const [detailError, setDetailError] = useState('');
  const [query, setQuery] = useState('MATCH (n) RETURN n LIMIT 25');
  const [results, setResults] = useState(null);
  const [queryError, setQueryError] = useState('');
  const [form, setForm] = useState(blank);
  const [snapshotName, setSnapshotName] = useState('');
  const [restoreName, setRestoreName] = useState('');
  const [notice, setNotice] = useState(null);
  const [writing, setWriting] = useState(false);
  const [loading, setLoading] = useState(false);
  const selection = useRef(latestOnly());
  const queries = useRef(latestOnly());
  const shown = useRef(null);
  const live = useRef(true);
  useEffect(() => () => {live.current = false; selection.current.cancel(); queries.current.cancel();}, []);

  const loadGraphs = useCallback(async (index, tokenList) => {
    setLoading(true);
    try {
      const result = await fetchPage(request, region, '/graphs', 'graphs', tokenList[index], {});
      if (!live.current) return;
      setGraphs(result.items); setPage(index); setNext(result.next); setTokens(nextPage(tokenList, index, result.next)); setListError('');
    } catch (error) {
      if (live.current) setListError(error.message);
    } finally {
      if (live.current) setLoading(false);
    }
  }, [region, request]);

  // Loads the chosen graph and all of its snapshots; a load for a graph that
  // is no longer chosen publishes nothing.
  const loadDetail = useCallback(async (id, session) => {
    try {
      const graph = await send(request, region, '/graphs/' + id, 'GET', undefined, session.signal);
      const all = await collectPages(token => fetchPage(request, region, '/snapshots', 'graphSnapshots', token, {graphIdentifier: id}, session.signal));
      if (!live.current || !session.current()) return;
      setDetail(graph); setSnapshots(all.items); setDetailError(all.truncated ? t('Only the first pages of snapshots are shown.', '最初のページのスナップショットのみ表示しています。') : '');
    } catch (error) {
      if (live.current && session.current()) setDetailError(error.message);
    }
  }, [region, request, t]);

  function choose(id) {
    if (writing) return;
    queries.current.cancel();
    setChosen(id); setDetail(null); setSnapshots([]); setDetailError(''); setResults(null); setQueryError('');
    if (!id) {selection.current.cancel(); shown.current = null; return;}
    const session = selection.current.start();
    shown.current = session;
    loadDetail(id, session);
  }

  useEffect(() => {loadGraphs(0, ['']);}, [loadGraphs]);

  // A write keeps the graph it was started for and refreshes only that graph.
  async function write(label, action) {
    if (writing) return;
    const id = chosen, session = shown.current;
    setWriting(true); onPending(true); setNotice(null);
    try {
      await action(id);
      if (!live.current) return;
      setNotice({type: 'success', message: label});
      await loadGraphs(0, ['']);
      if (id && session && shown.current === session) {
        const again = selection.current.start();
        shown.current = again;
        await loadDetail(id, again);
      }
    } catch (error) {
      if (live.current) setNotice({type: 'error', message: error.message});
    } finally {
      if (live.current) setWriting(false);
      onPending(false);
    }
  }

  async function execute() {
    if (!chosen) return;
    const session = queries.current.start();
    setQueryError(''); setResults(null);
    try {
      const rows = await runQuery(request, region, chosen, query, session.signal);
      if (live.current && session.current()) setResults(rows);
    } catch (error) {
      if (live.current && session.current()) setQueryError(error.message);
    }
  }

  const columns = results ? resultColumns(results) : [];
  const status = detail?.status;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Graph data is stored by the simulator and queried with an openCypher subset. No compute, endpoint or replica exists.',
      'グラフデータはシミュレーターが保存し、openCypher のサブセットで照会します。コンピュート、エンドポイント、レプリカは存在しません。')}>{t('Neptune Analytics graphs', 'Neptune Analytics グラフ')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error" header={t('Graphs could not be listed', 'グラフを一覧できませんでした')}>{listError}</Alert>}
        <SelectableTable label={t('Graphs', 'グラフ')} rowName={g => g.name} items={graphs} trackBy="id" selectedItems={graphs.filter(g => g.id === chosen)}
          onSelectionChange={({detail: d}) => choose(d.selectedItems[0]?.id || null)}
          loading={loading && !graphs.length} loadingText={t('Loading', '読み込み中')}
          empty={<Box textAlign="center">{t('No graphs', 'グラフがありません')}</Box>}
          header={<Header counter={'(' + graphs.length + (next ? '+' : '') + ')'}>{t('Graphs', 'グラフ')}</Header>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: g => g.name},
            {id: 'id', header: 'ID', minWidth: 140, cell: g => g.id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: g => g.status},
            {id: 'memory', header: 'm-NCU', minWidth: 90, cell: g => g.provisionedMemory},
            {id: 'protection', header: t('Deletion protection', '削除保護'), minWidth: 150, cell: g => g.deletionProtection ? t('On', 'オン') : t('Off', 'オフ')}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={loading || writing || page === 0} onClick={() => loadGraphs(page - 1, tokens)}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={loading || writing || !next} onClick={() => loadGraphs(page + 1, tokens)}>{t('Next page', '次のページ')}</Button>
          <Button iconName="refresh" disabled={loading || writing} onClick={() => loadGraphs(page, tokens)}>{t('Refresh', '更新')}</Button>
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Graph name', 'グラフ名')}><Input value={form.name} disabled={writing} onChange={({detail: d}) => setForm(f => ({...f, name: d.value}))}/></FormField>
          <FormField label={t('Memory (m-NCU, 16 to 24576)', 'メモリ（m-NCU、16〜24576）')}><Input value={form.memory} disabled={writing} onChange={({detail: d}) => setForm(f => ({...f, memory: d.value}))}/></FormField>
          <Checkbox checked={form.protection} disabled={writing} onChange={({detail: d}) => setForm(f => ({...f, protection: d.checked}))}>{t('Deletion protection', '削除保護')}</Checkbox>
          <Button variant="primary" disabled={writing || !validName(form.name, 'g-') || !validMemory(form.memory)}
            onClick={() => write(t('Graph created', 'グラフを作成しました'), async () => {await send(request, region, '/graphs', 'POST', graphBody(form)); setForm(blank);})}>{t('Create graph', 'グラフを作成')}</Button>
        </SpaceBetween>
        {notice && <Alert type={notice.type}>{notice.message}</Alert>}
      </SpaceBetween>
    </Container>
    {chosen && <Container header={<Header variant="h2">{t('Graph ', 'グラフ ') + chosen}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error" header={t('The graph could not be loaded', 'グラフを読み込めませんでした')}>{detailError}</Alert>}
        {detail && <Box>{t('Status', 'ステータス')}: {status} · {t('Created', '作成')}: {formatTime(detail.createTime)}{detail.sourceSnapshotId ? ' · ' + t('Restored from ', '復元元 ') + detail.sourceSnapshotId : ''}</Box>}
        <SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" disabled={writing} onClick={() => choose(chosen)}>{t('Refresh', '更新')}</Button>
          <Button disabled={writing || status !== 'AVAILABLE'} onClick={() => write(t('Graph stopping', 'グラフを停止しています'), id => send(request, region, '/graphs/' + id + '/stop', 'POST'))}>{t('Stop', '停止')}</Button>
          <Button disabled={writing || status !== 'STOPPED'} onClick={() => write(t('Graph starting', 'グラフを起動しています'), id => send(request, region, '/graphs/' + id + '/start', 'POST'))}>{t('Start', '起動')}</Button>
          <Button disabled={writing || status !== 'AVAILABLE' || !detail} onClick={() => write(t('Deletion protection changed', '削除保護を変更しました'), id => send(request, region, '/graphs/' + id, 'PATCH', {deletionProtection: !detail.deletionProtection}))}>
            {detail?.deletionProtection ? t('Turn off deletion protection', '削除保護をオフ') : t('Turn on deletion protection', '削除保護をオン')}</Button>
          <Button disabled={writing || status !== 'AVAILABLE'} onClick={() => write(t('Graph data reset', 'グラフデータをリセットしました'), id => send(request, region, '/graphs/' + id, 'PUT', {skipSnapshot: true}))}>{t('Reset data', 'データをリセット')}</Button>
          <Button disabled={writing || !detail || detail.deletionProtection || !['AVAILABLE', 'STOPPED'].includes(status)} onClick={() => write(t('Graph deleted', 'グラフを削除しました'), async id => {
            await send(request, region, '/graphs/' + id + '?skipSnapshot=true', 'DELETE'); setChosen(null); setDetail(null); setSnapshots([]); selection.current.cancel(); shown.current = null;})}>{t('Delete', '削除')}</Button>
        </SpaceBetween>
        <Table items={snapshots} trackBy="id" header={<Header counter={'(' + snapshots.length + ')'}>{t('Snapshots', 'スナップショット')}</Header>}
          empty={<Box textAlign="center">{t('No snapshots', 'スナップショットがありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: s => s.name},
            {id: 'id', header: 'ID', minWidth: 150, cell: s => s.id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: s => s.status},
            {id: 'time', header: t('Created', '作成'), minWidth: 200, cell: s => formatTime(s.snapshotCreateTime)},
            {id: 'actions', header: '', minWidth: 260, cell: s => <SpaceBetween direction="horizontal" size="xs">
              <Button disabled={writing || s.status !== 'AVAILABLE' || !validName(restoreName, 'g-')} onClick={() => write(t('Graph restored', 'グラフを復元しました'),
                async () => {await send(request, region, '/snapshots/' + s.id + '/restore', 'POST', {graphName: restoreName, deletionProtection: false}); setRestoreName('');})}>{t('Restore', '復元')}</Button>
              <Button disabled={writing || s.status !== 'AVAILABLE'} onClick={() => write(t('Snapshot deleted', 'スナップショットを削除しました'), () => send(request, region, '/snapshots/' + s.id, 'DELETE'))}>{t('Delete', '削除')}</Button>
            </SpaceBetween>}]}/>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Snapshot name', 'スナップショット名')}><Input value={snapshotName} disabled={writing} onChange={({detail: d}) => setSnapshotName(d.value)}/></FormField>
          <Button disabled={writing || status !== 'AVAILABLE' || !validName(snapshotName, 'gs-')} onClick={() => write(t('Snapshot started', 'スナップショットを開始しました'),
            async id => {await send(request, region, '/snapshots', 'POST', {graphIdentifier: id, snapshotName}); setSnapshotName('');})}>{t('Create snapshot', 'スナップショットを作成')}</Button>
          <FormField label={t('Name of a restored graph', '復元するグラフの名前')}><Input value={restoreName} disabled={writing} onChange={({detail: d}) => setRestoreName(d.value)}/></FormField>
        </SpaceBetween>
        <FormField label={t('openCypher query', 'openCypher クエリ')}><Textarea value={query} rows={3} onChange={({detail: d}) => setQuery(d.value)}/></FormField>
        <Button variant="primary" disabled={writing || !query.trim()} onClick={execute}>{t('Run query', 'クエリを実行')}</Button>
        {queryError && <Alert type="error" header={t('The query was refused', 'クエリは拒否されました')}>{queryError}</Alert>}
        {results && <Table items={results.map((row, i) => ({...row, '#': i}))} trackBy="#" header={<Header counter={'(' + results.length + ')'}>{t('Results', '結果')}</Header>}
          empty={<Box textAlign="center">{t('No rows', '行がありません')}</Box>}
          columnDefinitions={columns.map(name => ({id: name, header: name, minWidth: 140, cell: row => cellText(row[name])}))}/>}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
