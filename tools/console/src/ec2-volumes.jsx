import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {readEC2BlockStore} from './ec2-response.mjs';

const loading = {status: 'loading', volumes: [], snapshots: []};
const wrap = text => <span className="resource-identifier">{text || '—'}</span>;

// The Amazon EBS volumes and snapshots of the Region, as DescribeVolumes and
// DescribeSnapshots return them. They are changed through the API.
export default function EC2Volumes({request, region}) {
  const {t} = useLocale();
  const [state, setState] = useState(loading), [refresh, setRefresh] = useState(0);
  useEffect(() => {
    const pending = new AbortController();
    setState(loading);
    Promise.all(['volumes', 'snapshots'].map(kind => readEC2BlockStore(request, region, kind, pending.signal))).then(([volumes, snapshots]) => {
      if (!pending.signal.aborted) setState({status: 'ready', volumes, snapshots});
    }, error => {
      if (!pending.signal.aborted) setState({...loading, status: 'error', message: error.message});
    });
    return () => pending.abort();
  }, [request, region, refresh]);

  const tags = {id: 'tags', header: t('Tags', 'タグ'), cell: row => wrap(row.tags.map(tag => tag.key + '=' + tag.value).join(', '))};
  const size = {id: 'size', header: t('Size', 'サイズ'), cell: row => row.size + ' GiB'};
  const status = {id: 'state', header: t('State', '状態'), cell: row => row.state};
  const table = (title, items, columnDefinitions, empty) => <Table variant="container" trackBy="id" items={items} wrapLines
    loading={state.status === 'loading'} loadingText={t('Loading resources', 'リソースを読み込み中')}
    header={<Header variant="h2" counter={'(' + items.length + ')'}>{title}</Header>}
    ariaLabels={{tableLabel: title}} columnDefinitions={columnDefinitions} empty={<Box color="text-body-secondary">{empty}</Box>}/>;
  return <SpaceBetween size="m">
    <Header variant="h2" description={t('No instance of the simulator attaches a volume. Create and delete them with the EC2 API; the EBS direct APIs read and write the blocks of snapshots.',
      'シミュレーターのインスタンスはボリュームをアタッチしません。作成と削除は EC2 API で行い、スナップショットのブロックは EBS direct API で読み書きします。')}
      actions={<Button iconName="refresh" loading={state.status === 'loading'} onClick={() => setRefresh(n => n + 1)}>{t('Refresh volumes', 'ボリュームを更新')}</Button>}>
      {t('Elastic Block Store', 'Elastic Block Store')}</Header>
    {state.status === 'error' ? <Alert type="error" header={t('Could not read volumes and snapshots', 'ボリュームとスナップショットを読み取れませんでした')}>{state.message}</Alert> : <SpaceBetween size="m">
      {table(t('Volumes', 'ボリューム'), state.volumes, [
        {id: 'id', header: t('Volume ID', 'ボリューム ID'), cell: row => wrap(row.id)}, status, size,
        {id: 'type', header: t('Volume type', 'ボリュームタイプ'), cell: row => row.type},
        {id: 'zone', header: t('Availability Zone', 'アベイラビリティーゾーン'), cell: row => row.zone},
        {id: 'snapshot', header: t('Snapshot ID', 'スナップショット ID'), cell: row => wrap(row.snapshot)}, tags,
      ], t('No volumes are recorded in this Region.', 'このリージョンに記録されたボリュームはありません。'))}
      {table(t('Snapshots', 'スナップショット'), state.snapshots, [
        {id: 'id', header: t('Snapshot ID', 'スナップショット ID'), cell: row => wrap(row.id)}, status, size,
        {id: 'volume', header: t('Volume ID', 'ボリューム ID'), cell: row => wrap(row.volume)},
        {id: 'started', header: t('Started', '開始日時'), cell: row => row.started},
        {id: 'description', header: t('Description', '説明'), cell: row => wrap(row.description)}, tags,
      ], t('No snapshots are recorded in this Region.', 'このリージョンに記録されたスナップショットはありません。'))}
    </SpaceBetween>}
  </SpaceBetween>;
}
