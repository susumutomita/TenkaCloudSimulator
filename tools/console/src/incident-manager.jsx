import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {describe, detailRows, eventRows, followPages, impactLabel, incidentRows, noteRequest, relatedRows, replicationRow, resolveRequest} from './incident-manager.mjs';

// Incident Manager view over the native API under the selected principal.
// Nothing is paged, engaged, posted or run: engagements and runbooks are only
// stored references of response plans.
export default function IncidentManager({region, request}) {
  const {t} = useLocale();
  const [set, setSet] = useState(null), [incidents, setIncidents] = useState({items: [], truncated: false});
  const [chosen, setChosen] = useState(null), [note, setNote] = useState('');
  const [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);
  const active = handle => pending.current === handle && !handle.signal.aborted;
  function begin() {
    pending.current?.abort();
    const handle = new AbortController();
    pending.current = handle; setLoading(true); setError('');
    return handle;
  }
  async function call(descriptor, handle) {
    const response = await request(descriptor.path, {method: descriptor.method, signal: handle.signal, body: descriptor.body,
      headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'ssm-incidents', 'X-Simulator-Region': region}});
    const data = await response.json();
    if (response.ok === false) throw Error(data?.message || 'Request failed.');
    return data;
  }
  const pages = (operation, input, parse, handle) => followPages(async token => {
    const page = parse(await call(describe(operation, token ? {...input, nextToken: token} : input), handle));
    return page;
  });
  async function load() {
    const handle = begin();
    try {
      const listed = await call(describe('ListReplicationSets'), handle);
      const arns = Array.isArray(listed?.replicationSetArns) ? listed.replicationSetArns : [];
      const found = arns.length ? replicationRow(await call(describe('GetReplicationSet', {arn: arns[0]}), handle)) : null;
      const records = await pages('ListIncidentRecords', {}, incidentRows, handle);
      if (active(handle)) { setSet(found); setIncidents(records); }
    } catch (cause) {
      if (active(handle)) setError(cause.message);
    } finally { if (active(handle)) { pending.current = null; setLoading(false); } }
  }
  async function open(arn) {
    const handle = begin();
    try {
      const detail = detailRows(await call(describe('GetIncidentRecord', {arn}), handle));
      const events = await pages('ListTimelineEvents', {incidentRecordArn: arn, sortBy: 'EVENT_TIME', sortOrder: 'ASCENDING'}, eventRows, handle);
      const related = await pages('ListRelatedItems', {incidentRecordArn: arn}, relatedRows, handle);
      if (active(handle)) setChosen({detail, events, related});
    } catch (cause) {
      if (active(handle)) setError(cause.message);
    } finally { if (active(handle)) { pending.current = null; setLoading(false); } }
  }
  async function change(descriptor, arn) {
    const handle = begin();
    try {
      await call(descriptor, handle);
    } catch (cause) {
      if (active(handle)) setError(cause.message);
      if (active(handle)) { pending.current = null; setLoading(false); }
      return;
    }
    if (active(handle)) { pending.current = null; setNote(''); await load(); await open(arn); }
  }
  useEffect(() => { load(); return () => pending.current?.abort(); }, []);

  const statusType = status => status === 'OPEN' ? 'warning' : 'success';
  const truncated = list => list.truncated && <Alert type="warning">{t('The list is truncated: more pages exist than this panel follows.', '一覧は途中で切り詰められています。このパネルが辿るページ数を超える続きがあります。')}</Alert>;
  const incidentColumns = [
    {id: 'title', header: t('Title', 'タイトル'), isRowHeader: true, minWidth: 200, cell: item =>
      <Link href="#" onFollow={event => { event.preventDefault(); open(item.arn); }}>{item.title}</Link>},
    {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>},
    {id: 'impact', header: t('Impact', '影響度'), minWidth: 130, cell: item => impactLabel(item.impact)},
    {id: 'created', header: t('Created (UTC)', '作成時刻 (UTC)'), minWidth: 190, cell: item => item.created},
    {id: 'resolved', header: t('Resolved (UTC)', '解決時刻 (UTC)'), minWidth: 190, cell: item => item.resolved},
  ];
  const eventColumns = [
    {id: 'time', header: t('Event time (UTC)', 'イベント時刻 (UTC)'), isRowHeader: true, minWidth: 190, cell: item => item.time},
    {id: 'type', header: t('Type', '種類'), minWidth: 130, cell: item => item.type},
    {id: 'id', header: t('Event ID', 'イベント ID'), minWidth: 260, cell: item => <code style={{overflowWrap: 'anywhere'}}>{item.id}</code>},
  ];
  const relatedColumns = [
    {id: 'type', header: t('Type', '種類'), isRowHeader: true, minWidth: 130, cell: item => item.type},
    {id: 'title', header: t('Title', 'タイトル'), minWidth: 160, cell: item => item.title || '-'},
    {id: 'target', header: t('Reference', '参照'), minWidth: 260, cell: item => <span style={{overflowWrap: 'anywhere'}}>{item.kind + ': ' + item.target}</span>},
  ];
  const detail = chosen?.detail;
  return <Container header={<Header variant="h2" counter={'(' + incidents.items.length + (incidents.truncated ? '+' : '') + ')'}
    description={t('Nothing is paged, engaged, posted or run: contacts, chat channels and runbooks of a response plan are stored references only.',
      '通知・呼び出し・チャット投稿・実行は一切行いません。対応計画の連絡先、チャットチャネル、ランブックは保存された参照にすぎません。')}
    actions={<Button iconName="refresh" disabled={loading} onClick={() => load()}>{t('Refresh incidents', 'インシデントを更新')}</Button>}>
    {t('Incident Manager', 'Incident Manager')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error" header={t('The incident request failed', 'インシデントの取得に失敗しました')}>{error}</Alert>}
      <Box>
        {set ? <SpaceBetween size="xs"><StatusIndicator type={set.status === 'ACTIVE' ? 'success' : 'in-progress'}>{t('Replication set', 'レプリケーションセット') + ': ' + set.status}</StatusIndicator>
          <span>{t('Regions', 'リージョン') + ': ' + set.regions.map(r => r.name + ' (' + r.status + ')').join(', ')}</span>
          <span>{t('Deletion protection', '削除保護') + ': ' + (set.protected ? t('on', '有効') : t('off', '無効'))}</span></SpaceBetween>
          : <StatusIndicator type="warning">{t('No replication set: incidents cannot be started until CreateReplicationSet runs.', 'レプリケーションセットがありません。CreateReplicationSet を実行するまでインシデントを開始できません。')}</StatusIndicator>}
      </Box>
      {truncated(incidents)}
      <Table variant="embedded" loading={loading && !incidents.items.length} loadingText={t('Loading incidents', 'インシデントを読み込み中')}
        items={incidents.items} columnDefinitions={incidentColumns} trackBy="arn" wrapLines
        ariaLabels={{tableLabel: t('Incident records', 'インシデントレコード')}}
        empty={<Box textAlign="center" color="inherit">{t('No incident record is stored.', 'インシデントレコードはありません。')}</Box>}/>
      {detail && <SpaceBetween size="m">
        <Header variant="h3" description={<code style={{overflowWrap: 'anywhere'}}>{detail.arn}</code>}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button variant="primary" disabled={loading || detail.status === 'RESOLVED'} onClick={() => change(resolveRequest(detail.arn), detail.arn)}>{t('Resolve incident', 'インシデントを解決')}</Button>
            <Button onClick={() => setChosen(null)}>{t('Close details', '詳細を閉じる')}</Button></SpaceBetween>}>{detail.title}</Header>
        <span>{[detail.status, impactLabel(detail.impact), t('created', '作成') + ' ' + detail.created, t('resolved', '解決') + ' ' + detail.resolved,
          t('source', '発生元') + ' ' + detail.source].join(' | ')}</span>
        {detail.summary && <span>{detail.summary}</span>}
        {truncated(chosen.events)}
        <Table variant="embedded" items={chosen.events.items} columnDefinitions={eventColumns} trackBy="id" wrapLines
          ariaLabels={{tableLabel: t('Timeline events', 'タイムラインイベント')}} header={<Header variant="h3" counter={'(' + chosen.events.items.length + ')'}>{t('Timeline', 'タイムライン')}</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No timeline event is stored.', 'タイムラインイベントはありません。')}</Box>}/>
        {truncated(chosen.related)}
        <Table variant="embedded" items={chosen.related.items} columnDefinitions={relatedColumns} trackBy="id" wrapLines
          ariaLabels={{tableLabel: t('Related items', '関連アイテム')}} header={<Header variant="h3" counter={'(' + chosen.related.items.length + ')'}>{t('Related items', '関連アイテム')}</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No related item is stored.', '関連アイテムはありません。')}</Box>}/>
        <FormField label={t('Add a note to the timeline', 'タイムラインにメモを追加')}>
          <SpaceBetween direction="horizontal" size="xs">
            <Input value={note} onChange={event => setNote(event.detail.value)} placeholder={t('Note text', 'メモの内容')}/>
            <Button disabled={loading || !note.trim()} onClick={() => change(noteRequest(detail.arn, note.trim(), Date.now()), detail.arn)}>{t('Add note', 'メモを追加')}</Button>
          </SpaceBetween>
        </FormField>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
