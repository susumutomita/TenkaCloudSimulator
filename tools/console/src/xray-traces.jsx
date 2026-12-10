import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {recentWindow, secondsText, segmentRows, summariesPath, summaryQuery, traceRows, tracesPath} from './xray-traces.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Read-only view of the traces stored by PutTraceSegments in the selected
// Region. Both tables come from the native API under the selected principal.
export default function XRayTraces({region, request}) {
  const {t} = useLocale();
  const [range, setRange] = useState(null), [rows, setRows] = useState([]), [next, setNext] = useState('');
  const [chosen, setChosen] = useState(null), [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);
  const active = handle => pending.current === handle && !handle.signal.aborted;
  function begin() {
    pending.current?.abort();
    const handle = new AbortController();
    pending.current = handle; setLoading(true); setError('');
    return handle;
  }
  async function call(path, input, handle) {
    const response = await request(path, {method: 'POST', signal: handle.signal, body: JSON.stringify(input),
      headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'xray', 'X-Simulator-Region': region}});
    return response.json();
  }
  async function load(more) {
    const handle = begin();
    const query = more ? range : recentWindow(Date.now());
    if (!more) { setRows([]); setNext(''); setChosen(null); setRange(query); }
    try {
      const page = traceRows(await call(summariesPath, summaryQuery(query, more ? next : ''), handle));
      if (active(handle)) { setRows(current => more ? [...current, ...page.rows] : page.rows); setNext(page.next); }
    } catch (cause) {
      if (active(handle)) setError(cause.message);
    } finally { if (active(handle)) { pending.current = null; setLoading(false); } }
  }
  async function open(id) {
    const handle = begin();
    setChosen(null);
    try {
      const data = await call(tracesPath, {TraceIds: [id]}, handle);
      if (!active(handle)) return;
      const trace = Array.isArray(data?.Traces) ? data.Traces.find(item => item?.Id === id) : null;
      if (!trace) throw Error(t('The trace is no longer stored.', 'このトレースはすでに保存されていません。'));
      setChosen({id, segments: segmentRows(trace)});
    } catch (cause) {
      if (active(handle)) setError(cause.message);
    } finally { if (active(handle)) { pending.current = null; setLoading(false); } }
  }
  useEffect(() => { load(false); return () => pending.current?.abort(); }, []);

  const flagLabel = {fault: t('Fault', 'フォールト'), error: t('Error', 'エラー'), throttle: t('Throttle', 'スロットル')};
  const outcome = (item, settled) => item.flags.length
    ? <SpaceBetween direction="horizontal" size="xs">{item.flags.map(name =>
      <StatusIndicator key={name} type={name === 'throttle' ? 'warning' : 'error'}>{flagLabel[name]}</StatusIndicator>)}</SpaceBetween>
    : settled ? <StatusIndicator type="success">{t('No fault or error', 'フォールト・エラーなし')}</StatusIndicator> : '-';
  const progress = open => open
    ? <StatusIndicator type="in-progress">{t('In progress', '進行中')}</StatusIndicator>
    : <StatusIndicator type="success">{t('Complete', '完了')}</StatusIndicator>;
  const traceColumns = [
    {id: 'id', header: t('Trace ID', 'トレース ID'), isRowHeader: true, minWidth: 200, cell: item =>
      <Link href="#" onFollow={event => { event.preventDefault(); open(item.id); }}>{item.id}</Link>},
    {id: 'started', header: t('Started (UTC)', '開始時刻 (UTC)'), minWidth: 150, cell: item => item.started},
    {id: 'duration', header: t('Duration', '所要時間'), minWidth: 110, cell: item => secondsText(item.duration)},
    {id: 'response', header: t('Response time', '応答時間'), minWidth: 110, cell: item => secondsText(item.responseTime)},
    {id: 'result', header: t('Result', '結果'), minWidth: 130, cell: item => outcome(item, item.rooted)},
    {id: 'request', header: t('HTTP request', 'HTTP リクエスト'), minWidth: 180, cell: item =>
      [item.method, item.url, item.status].filter(value => value !== undefined).join(' ') || '-'},
    {id: 'state', header: t('State', '状態'), minWidth: 140, cell: item => progress(item.partial)},
  ];
  const segmentColumns = [
    {id: 'name', header: t('Name', '名前'), isRowHeader: true, minWidth: 160, cell: item =>
      <span style={{paddingInlineStart: (item.depth * 16) + 'px', overflowWrap: 'anywhere'}}>{item.name}</span>},
    {id: 'id', header: t('Segment ID', 'セグメント ID'), minWidth: 170, cell: item => exact(item.id)},
    {id: 'parent', header: t('Parent ID', '親 ID'), minWidth: 170, cell: item => item.parent ? exact(item.parent) : '-'},
    {id: 'started', header: t('Started (UTC)', '開始時刻 (UTC)'), minWidth: 150, cell: item => item.started},
    {id: 'duration', header: t('Duration', '所要時間'), minWidth: 110, cell: item => secondsText(item.duration)},
    {id: 'result', header: t('Result', '結果'), minWidth: 130, cell: item => outcome(item, !item.inProgress)},
    {id: 'state', header: t('State', '状態'), minWidth: 140, cell: item => progress(item.inProgress)},
  ];
  return <Container header={<Header variant="h2" counter={'(' + rows.length + (next ? '+' : '') + ')'}
    description={t('Traces whose ID time is within the last 6 hours, newest first, read with GetTraceSummaries. Choose a trace ID to read its stored segments with BatchGetTraces.',
      'トレース ID の時刻が過去 6 時間以内のトレースを、GetTraceSummaries で新しい順に取得します。トレース ID を選ぶと、保存済みのセグメントを BatchGetTraces で取得します。')}
    actions={<Button iconName="refresh" disabled={loading} onClick={() => load(false)}>{t('Refresh traces', 'トレースを更新')}</Button>}>
    {t('Stored traces', '保存済みトレース')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error" header={t('The trace request failed', 'トレースの取得に失敗しました')}>{error}</Alert>}
      <Table variant="embedded" loading={loading && !rows.length} loadingText={t('Loading traces', 'トレースを読み込み中')}
        items={rows} columnDefinitions={traceColumns} trackBy="id" wrapLines
        ariaLabels={{tableLabel: t('Stored traces', '保存済みトレース')}}
        empty={<Box textAlign="center" color="inherit">{t('No trace ID is dated within the last 6 hours in this Region.', 'このリージョンには、過去 6 時間以内のトレース ID はありません。')}</Box>}/>
      {next && <Button disabled={loading} onClick={() => load(true)}>{t('Load more traces', 'さらに読み込む')}</Button>}
      {chosen && <Table variant="embedded" items={chosen.segments} columnDefinitions={segmentColumns} trackBy="id" wrapLines
        ariaLabels={{tableLabel: t('Segments of the selected trace', '選択したトレースのセグメント')}}
        header={<Header variant="h3" counter={'(' + chosen.segments.length + ')'} description={exact(chosen.id)}
          actions={<Button disabled={loading} onClick={() => setChosen(null)}>{t('Close segments', 'セグメントを閉じる')}</Button>}>
          {t('Segments', 'セグメント')}</Header>}/>}
    </SpaceBetween>
  </Container>;
}
