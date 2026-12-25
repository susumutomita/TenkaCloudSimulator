import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {memDBACLRows, memDBCall, memDBCanDelete, memDBClusterRows, memDBLatestLoader, memDBListAll, memDBStatusType} from './memorydb-clusters.mjs';

// useSection keeps one list's rows, error and in-flight request apart from
// every other section: a newer load aborts the older one, and an older
// response never replaces a newer one.
function useSection(load) {
  const [state, setState] = useState({rows: [], error: '', loading: false});
  const loader = useRef(null);
  if (!loader.current) loader.current = memDBLatestLoader();
  useEffect(() => () => loader.current.abort(), []);
  const reload = () => {
    setState(s => ({...s, loading: true, error: ''}));
    return loader.current.run(load, rows => setState({rows, error: '', loading: false}),
      error => setState(s => ({...s, error: error.message, loading: false})));
  };
  return [state, reload];
}

export default function MemoryDBClusters({region, request, onPending}) {
  const {t} = useLocale();
  const [clusters, loadClusters] = useSection(async signal => memDBClusterRows(await memDBListAll(request, region, 'DescribeClusters', 'Clusters', signal)));
  const [acls, loadACLs] = useSection(async signal => memDBACLRows(await memDBListAll(request, region, 'DescribeACLs', 'ACLs', signal)));
  const [chosen, setChosen] = useState([]);
  const [confirm, setConfirm] = useState(false);
  const [deletion, setDeletion] = useState(null);
  const [busy, setBusy] = useState(false);
  const refresh = () => {setChosen([]); loadClusters(); loadACLs();};
  useEffect(() => {refresh();}, [region]);
  const cluster = chosen[0];
  const remove = async () => {
    setConfirm(false);
    if (!cluster || busy) return;
    setBusy(true); onPending?.(true); setDeletion(null);
    try {
      const out = await memDBCall(request, region, 'DeleteCluster', {ClusterName: cluster.name});
      setDeletion({type: 'success', message: t('Deleted cluster ', 'クラスターを削除しました: ') + (out.Cluster?.Name || cluster.name)});
      refresh();
    } catch (error) {
      setDeletion({type: 'error', message: error.message});
    } finally {
      setBusy(false); onPending?.(false);
    }
  };
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('Amazon MemoryDB clusters and ACLs', 'Amazon MemoryDB のクラスターと ACL')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('Redis cluster clients on this computer can connect to the endpoint of a cluster. With the open-access ACL, the password is a simulator access token. With any other ACL, it is an IAM authentication token for a user of the ACL.',
        'このコンピューターの Redis クラスタークライアントから、クラスターのエンドポイントに接続できます。open-access ACL では、パスワードはシミュレーターのアクセストークンです。ほかの ACL では、ACL のユーザーの IAM 認証トークンです。')}</Box>
      <SelectableTable label={t('Clusters', 'クラスター')} rowName={r => r.name}
        items={clusters.rows} trackBy="name" selectedItems={chosen} onSelectionChange={e => setChosen(e.detail.selectedItems)}
        loading={clusters.loading} loadingText={t('Loading clusters', 'クラスターを読み込み中')}
        header={<Header counter={'(' + clusters.rows.length + ')'} actions={<Button disabled={busy || !memDBCanDelete(cluster)} onClick={() => setConfirm(true)}>{t('Delete cluster', 'クラスターを削除')}</Button>}>
          {t('Clusters', 'クラスター')}</Header>}
        empty={<Box textAlign="center">{t('No clusters in this Region', 'このリージョンにクラスターはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 130, cell: r => r.name},
          {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: r => <StatusIndicator type={memDBStatusType(r.status)}>{r.status}</StatusIndicator>},
          {id: 'endpoint', header: t('Endpoint', 'エンドポイント'), minWidth: 150, cell: r => r.endpoint || '-'},
          {id: 'engine', header: t('Engine', 'エンジン'), minWidth: 110, cell: r => r.engine},
          {id: 'node', header: t('Node type', 'ノードタイプ'), minWidth: 130, cell: r => r.nodeType},
          {id: 'shards', header: t('Shards', 'シャード'), minWidth: 80, cell: r => r.shards},
          {id: 'acl', header: 'ACL', minWidth: 120, cell: r => r.acl},
          {id: 'tls', header: 'TLS', minWidth: 80, cell: r => r.tls ? t('Enabled', '有効') : t('Disabled', '無効')}]}/>
      {clusters.error && <Alert type="error" header={t('Clusters could not be read', 'クラスターを読み込めませんでした')}>{clusters.error}</Alert>}
      {deletion && <Alert type={deletion.type}>{deletion.message}</Alert>}
      <Table items={acls.rows} trackBy="name" loading={acls.loading} loadingText={t('Loading ACLs', 'ACL を読み込み中')}
        header={<Header counter={'(' + acls.rows.length + ')'}>{t('Access control lists', 'アクセスコントロールリスト')}</Header>}
        empty={<Box textAlign="center">{t('No ACLs', 'ACL はありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'status', header: t('Status', '状態'), minWidth: 140, cell: r => <StatusIndicator type={memDBStatusType(r.status)}>{r.status}</StatusIndicator>},
          {id: 'users', header: t('Users', 'ユーザー'), minWidth: 200, cell: r => r.users},
          {id: 'clusters', header: t('Clusters', 'クラスター'), minWidth: 200, cell: r => r.clusters}]}/>
      {acls.error && <Alert type="error" header={t('ACLs could not be read', 'ACL を読み込めませんでした')}>{acls.error}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete cluster', 'クラスターを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={remove}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete cluster ', 'クラスターを削除します：') + (cluster ? cluster.name : '')}
    </Modal>
  </Container>;
}
