import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {deliveriesPath, deliveryRows, deliverySummary} from './event-deliveries.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Delivery attempts recorded by PutEvents in the selected Region. The list is
// the newest 100 records; older ones are kept up to 1000 but not shown.
export default function EventDeliveries({region, request}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]), [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);
  async function load() {
    pending.current?.abort();
    const handle = new AbortController();
    pending.current = handle; setLoading(true); setError('');
    try {
      const response = await request(deliveriesPath(region), {signal: handle.signal});
      if (!response.ok) throw Error(t('The delivery list is unavailable', '配信の一覧を取得できません') + ' (' + response.status + ').');
      const next = deliveryRows(await response.json());
      if (pending.current === handle) setRows(next);
    } catch (cause) {
      if (pending.current === handle && !handle.signal.aborted) setError(cause.message);
    } finally { if (pending.current === handle) { pending.current = null; setLoading(false); } }
  }
  useEffect(() => { load(); return () => pending.current?.abort(); }, [region]);
  const {delivered, failed} = deliverySummary(rows);
  const columns = [
    {id: 'at', header: t('Time (UTC)', '時刻 (UTC)'), minWidth: 190, cell: item => item.at},
    {id: 'status', header: t('Result', '結果'), minWidth: 120, cell: item =>
      <StatusIndicator type={item.status === 'DELIVERED' ? 'success' : 'error'}>{item.status === 'DELIVERED' ? t('Delivered', '配信済み') : t('Failed', '失敗')}</StatusIndicator>},
    {id: 'bus', header: t('Event bus', 'イベントバス'), minWidth: 120, cell: item => item.bus},
    {id: 'rule', header: t('Rule', 'ルール'), minWidth: 120, cell: item => item.rule},
    {id: 'target', header: t('Target', 'ターゲット'), minWidth: 220, cell: item => <span>{item.targetId} {exact(item.targetArn)}</span>},
    {id: 'event', header: t('Event ID', 'イベント ID'), minWidth: 260, cell: item => exact(item.eventId)},
    {id: 'detail', header: t('Detail', '詳細'), minWidth: 260, cell: item => item.detail},
  ];
  return <Container header={<Header variant="h2" counter={'(' + rows.length + ')'}
    description={t('Newest 100 delivery attempts of PutEvents in this Region. A failed attempt is never counted as delivered.',
      'このリージョンで PutEvents が記録した最新 100 件の配信結果です。失敗した配信が配信済みとして数えられることはありません。')}
    actions={<Button iconName="refresh" disabled={loading} onClick={load}>{t('Refresh deliveries', '配信を更新')}</Button>}>
    {t('Event deliveries', 'イベントの配信')}</Header>}>
    {error && <Alert type="error" header={t('The delivery request failed', '配信の取得に失敗しました')}>{error}</Alert>}
    {rows.length > 0 && <Box variant="p">{t(delivered + ' delivered, ' + failed + ' failed', delivered + ' 件配信済み、' + failed + ' 件失敗')}</Box>}
    <Table variant="embedded" loading={loading && !rows.length} loadingText={t('Loading deliveries', '配信を読み込み中')}
      items={rows} columnDefinitions={columns} trackBy="sequence" wrapLines
      ariaLabels={{tableLabel: t('Event deliveries', 'イベントの配信')}}
      empty={<Box textAlign="center" color="inherit">{t('No event has been delivered in this Region.', 'このリージョンにはまだ配信記録がありません。')}</Box>}/>
  </Container>;
}
