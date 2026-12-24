import React, {useEffect, useMemo, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {createSectionLoader, sections, statusType} from './elasticache-caches.mjs';

function Section({section, region, request, title, empty, labels}) {
  const {t} = useLocale();
  const [state, setState] = useState({rows: [], error: '', loading: true, page: 0, hasNext: false});
  const loader = useMemo(() => createSectionLoader(request, region, section, setState), [request, region, section]);
  useEffect(() => { loader.refresh(); return () => loader.stop(); }, [loader]);
  return <Table items={state.rows} trackBy="name" loading={state.loading} loadingText={t('Loading', '読み込み中')} variant="embedded"
    header={<Header variant="h3" counter={'(' + t('page ', 'ページ ') + (state.page + 1) + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" disabled={state.loading} onClick={loader.refresh}>{t('Refresh', '更新')}</Button>
      <Button disabled={state.loading || state.page === 0} onClick={loader.previous}>{t('Previous', '前へ')}</Button>
      <Button disabled={state.loading || !state.hasNext} onClick={loader.next}>{t('Next', '次へ')}</Button></SpaceBetween>}>{title}</Header>}
    empty={state.error ? <Alert type="error">{state.error}</Alert> : <Box textAlign="center">{empty}</Box>}
    columnDefinitions={[
      {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: row => row.name},
      {id: 'status', header: t('Status', '状態'), minWidth: 160, cell: row => <StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
      ...section.columns.map((column, i) => ({id: column, header: labels[i], minWidth: 160, cell: row => row[column] || '-'}))]}/>;
}

export default function ElastiCacheCaches({region, request}) {
  const {t} = useLocale();
  const text = {
    clusters: [t('Cache clusters', 'キャッシュクラスター'), t('No cache clusters in this Region', 'このリージョンにキャッシュクラスターはありません'),
      [t('Engine', 'エンジン'), t('Node type', 'ノードタイプ'), t('Nodes', 'ノード数'), t('Endpoint', 'エンドポイント')]],
    groups: [t('Replication groups', 'レプリケーショングループ'), t('No replication groups in this Region', 'このリージョンにレプリケーショングループはありません'),
      [t('Engine', 'エンジン'), t('Node type', 'ノードタイプ'), t('Description', '説明'), t('Endpoint', 'エンドポイント')]],
    snapshots: [t('Snapshots', 'スナップショット'), t('No snapshots in this Region', 'このリージョンにスナップショットはありません'),
      [t('Source cluster', '取得元クラスター'), t('Source replication group', '取得元レプリケーショングループ'), t('Engine', 'エンジン')]],
  };
  return <Container header={<Header variant="h2">{t('Cache lifecycle', 'キャッシュのライフサイクル')}</Header>}>
    <SpaceBetween size="l">
      <Box>{t('Status is evaluated by the simulator clock on every read: creating, modifying and snapshotting each last 3 seconds. Redis clients on this computer connect to an endpoint with a simulator access token as the password. A snapshot holds configuration only.',
        '状態は読み取りのたびにシミュレーターの時計で評価されます。creating、modifying、snapshotting はそれぞれ 3 秒間です。このコンピューターの Redis クライアントは、シミュレーターのアクセストークンをパスワードにしてエンドポイントに接続できます。スナップショットが保持するのは設定のみです。')}</Box>
      {sections.map(section => <Section key={section.id} section={section} region={region} request={request}
        title={text[section.id][0]} empty={text[section.id][1]} labels={text[section.id][2]}/>)}
    </SpaceBetween>
  </Container>;
}
