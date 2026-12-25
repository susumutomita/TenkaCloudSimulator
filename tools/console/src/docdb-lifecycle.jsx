import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {allowedActions, createSectionLoader, runAction, sections, statusType, validSnapshotName} from './docdb-lifecycle.mjs';

const initial = {rows: [], error: '', loading: true, page: 0, hasNext: false};

function Section({state, loader, title, empty, labels, columns, selection}) {
  const {t} = useLocale();
  return <SelectableTable label={title} rowName={row => row.name} selectable={!!selection}
    items={state.rows} trackBy="name" loading={state.loading} loadingText={t('Loading', '読み込み中')} variant="embedded"
    {...selection}
    header={<Header variant="h3" counter={'(' + t('page ', 'ページ ') + (state.page + 1) + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" disabled={state.loading} onClick={loader.refresh}>{t('Refresh', '更新')}</Button>
      <Button disabled={state.loading || state.page === 0} onClick={loader.previous}>{t('Previous', '前へ')}</Button>
      <Button disabled={state.loading || !state.hasNext} onClick={loader.next}>{t('Next', '次へ')}</Button></SpaceBetween>}>{title}</Header>}
    empty={state.error ? <Alert type="error">{state.error}</Alert> : <Box textAlign="center">{empty}</Box>}
    columnDefinitions={[
      {id: 'name', header: t('Identifier', '識別子'), minWidth: 180, cell: row => row.name},
      {id: 'status', header: t('Status', '状態'), minWidth: 140, cell: row => <StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
      ...columns.map((column, i) => ({id: column, header: labels[i], minWidth: 150, cell: row => row[column] || '-'})),
      ...(state.rows.some(row => row.members) ? [{id: 'members', header: t('Instances', 'インスタンス'), minWidth: 180, cell: row => row.members?.join(', ') || '-'}] : [])]}/>;
}

export default function DocDBLifecycle({region, request, onPending}) {
  const {t} = useLocale();
  const [states, setStates] = useState({clusters: initial, instances: initial, snapshots: initial});
  const loaders = useMemo(() => Object.fromEntries(sections.map(section => [section.id,
    createSectionLoader(request, region, section, state => setStates(all => ({...all, [section.id]: state})))])), [request, region]);
  useEffect(() => { for (const loader of Object.values(loaders)) loader.refresh(); return () => { for (const loader of Object.values(loaders)) loader.stop(); }; }, [loaders]);
  const [selected, setSelected] = useState('');
  const [snapshot, setSnapshot] = useState('');
  const [acting, setActing] = useState(false);
  const [outcome, setOutcome] = useState(null);
  const alive = useRef(true);
  useEffect(() => () => { alive.current = false; }, []);
  // The selection names a row of the page on screen; another page or a refresh that drops it clears it.
  const row = states.clusters.rows.find(item => item.name === selected);
  const allowed = allowedActions(row);
  async function act(action) {
    if (acting || !row) return;
    const cluster = row.name;
    setActing(true); setOutcome(null); onPending(true);
    try {
      await runAction(request, region, action, cluster, snapshot.trim());
      if (!alive.current) return;
      setOutcome({type: 'success', message: action + ': ' + cluster});
      if (action === 'CreateDBClusterSnapshot') { setSnapshot(''); loaders.snapshots.refresh(); }
      loaders.clusters.reload(); loaders.instances.reload();
    } catch (error) {
      if (alive.current) setOutcome({type: 'error', message: error.message});
    } finally {
      if (alive.current) setActing(false);
      onPending(false);
    }
  }
  const text = {
    clusters: [t('DB clusters', 'DB クラスター'), t('No DB clusters in this Region', 'このリージョンに DB クラスターはありません'), [t('Engine', 'エンジン'), t('Engine version', 'エンジンバージョン'), t('Endpoint', 'エンドポイント')]],
    instances: [t('DB instances', 'DB インスタンス'), t('No DB instances in this Region', 'このリージョンに DB インスタンスはありません'),
      [t('Engine', 'エンジン'), t('Cluster', 'クラスター'), t('Instance class', 'インスタンスクラス')]],
    snapshots: [t('Cluster snapshots', 'クラスタースナップショット'), t('No cluster snapshots in this Region', 'このリージョンにクラスタースナップショットはありません'),
      [t('Engine', 'エンジン'), t('Cluster', 'クラスター'), t('Type', '種類'), t('Created', '作成日時')]],
  };
  const clusterSelection = {selectedItems: row ? [row] : [], isItemDisabled: () => acting,
    ariaLabels: {tableLabel: text.clusters[0]},
    onSelectionChange: e => { if (!acting) { setSelected(e.detail.selectedItems[0]?.name || ''); setOutcome(null); } }};
  return <Container header={<Header variant="h2">{t('DocumentDB and Neptune lifecycle', 'DocumentDB と Neptune のライフサイクル')}</Header>}>
    <SpaceBetween size="l">
      <Box>{t('Status of docdb and neptune clusters, instances and cluster snapshots is evaluated by the simulator clock on every read: creating, stopping and starting each last 3 seconds, and a stopped cluster starts again after seven days. MongoDB clients on this computer connect to the endpoint of a docdb cluster with an access key ID and its secret access key; neptune has no endpoint. A snapshot of a docdb cluster also holds its documents, and the RDS API restores it into a new cluster; one of a neptune cluster holds configuration only.',
        'docdb と neptune のクラスター、インスタンス、クラスタースナップショットの状態は読み取りのたびにシミュレーターの時計で評価されます。creating、stopping、starting はそれぞれ 3 秒間で、停止したクラスターは 7 日後に再び起動します。このコンピューターの MongoDB クライアントは、アクセスキー ID とシークレットアクセスキーで docdb クラスターのエンドポイントに接続できます。neptune にエンドポイントはありません。docdb クラスターのスナップショットはドキュメントも保持し、RDS API で新しいクラスターに復元できます。neptune クラスターのスナップショットが保持するのは設定のみです。')}</Box>
      <Section state={states.clusters} loader={loaders.clusters} title={text.clusters[0]} empty={text.clusters[1]} labels={text.clusters[2]}
        columns={sections[0].columns} selection={clusterSelection}/>
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={acting || !allowed.includes('StopDBCluster')} onClick={() => act('StopDBCluster')}>{t('Stop cluster', 'クラスターを停止')}</Button>
        <Button disabled={acting || !allowed.includes('StartDBCluster')} onClick={() => act('StartDBCluster')}>{t('Start cluster', 'クラスターを起動')}</Button>
        <FormField label={t('Snapshot identifier', 'スナップショット識別子')}><Input value={snapshot} disabled={acting} onChange={e => setSnapshot(e.detail.value)}/></FormField>
        <Button disabled={acting || !allowed.includes('CreateDBClusterSnapshot') || !validSnapshotName(snapshot.trim())}
          onClick={() => act('CreateDBClusterSnapshot')}>{t('Create cluster snapshot', 'クラスタースナップショットを作成')}</Button>
      </SpaceBetween>
      {outcome && <Alert type={outcome.type}>{outcome.message}</Alert>}
      {sections.slice(1).map(section => <Section key={section.id} state={states[section.id]} loader={loaders[section.id]}
        title={text[section.id][0]} empty={text[section.id][1]} labels={text[section.id][2]} columns={section.columns}/>)}
    </SpaceBetween>
  </Container>;
}
