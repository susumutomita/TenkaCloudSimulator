import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {odbCall, odbDeleteInput, odbErrorMessages, odbErrorState, odbLoadList, odbShown} from './odb-clusters.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Exadata VM clusters and Autonomous VM clusters of the selected Region, read
// and deleted through the native API. Nothing is provisioned in OCI: every
// cluster is FAILED with the reason the service returns.
export default function OdbClusters({request, region, onPending}) {
  const {t} = useLocale();
  const [lists, setLists] = useState({}), [errors, setErrors] = useState({});
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const report = (source, message) => setErrors(current => odbErrorState(current, source, message));
  const pending = useRef(null);
  useEffect(() => () => { if (pending.current) { pending.current.abort(); onPending(false); } }, []);

  useEffect(() => {
    const controller = new AbortController();
    for (const source of ['vm', 'autonomous'])
      odbLoadList(request, region, source, controller.signal, {report, publish: found => setLists(current => ({...current, [source]: found}))});
    return () => controller.abort();
  }, [request, region, revision]);

  async function remove(source, id) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); report('change', '');
    try {
      const {operation, input} = odbDeleteInput(source, id);
      await odbCall(request, region, operation, input, controller.signal);
      if (!controller.signal.aborted) setRevision(v => v + 1);
    } catch (cause) {
      if (!controller.signal.aborted) report('change', cause.message);
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); onPending(false); }
    }
  }

  const table = (source, title, empty) => {
    const list = odbShown(lists[source], region);
    if (!list) return !errors[source] && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>;
    return <>{list.truncated && <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>}
      <Table variant="embedded" wrapLines items={list.rows} trackBy="id"
        header={<Header counter={'(' + list.rows.length + ')'}>{t(...title)}</Header>}
        empty={<Box textAlign="center" color="inherit">{t(...empty)}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: row => row.name || '-'},
          {id: 'id', header: 'ID', minWidth: 160, cell: row => exact(row.id)},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 220, cell: row => <SpaceBetween size="xxs">
            <StatusIndicator type={row.status === 'FAILED' ? 'error' : 'info'}>{row.status}</StatusIndicator><Box variant="small">{row.reason}</Box></SpaceBetween>},
          {id: 'infrastructure', header: t('Exadata infrastructure', 'Exadata インフラストラクチャ'), minWidth: 160, cell: row => exact(row.infrastructure)},
          {id: 'network', header: t('ODB network', 'ODB ネットワーク'), minWidth: 160, cell: row => exact(row.network)},
          {id: 'delete', header: t('Actions', '操作'), width: 130, minWidth: 130, cell: row => <Button disabled={busy}
            ariaLabel={t('Delete cluster ', '次のクラスターを削除: ') + row.id} onClick={() => remove(source, row.id)}>{t('Delete', '削除')}</Button>}]}/></>;
  };
  return <Container header={<Header variant="h2" description={t('Nothing is provisioned in Oracle Cloud Infrastructure: every cluster is recorded FAILED with the reason below.',
    'Oracle Cloud Infrastructure には何もプロビジョニングされません。すべてのクラスターは以下の理由とともに FAILED として記録されます。')}
    actions={<Button onClick={() => setRevision(v => v + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('VM clusters', 'VM クラスター')}</Header>}>
    <SpaceBetween size="m">
      {odbErrorMessages(errors).map(item => <Alert key={item.source} type="error" header={t(...item.label)}>{item.message}</Alert>)}
      {table('vm', ['Exadata VM clusters', 'Exadata VM クラスター'], ['No Exadata VM clusters', 'Exadata VM クラスターはありません'])}
      {table('autonomous', ['Autonomous VM clusters', 'Autonomous VM クラスター'], ['No Autonomous VM clusters', 'Autonomous VM クラスターはありません'])}
    </SpaceBetween>
  </Container>;
}
