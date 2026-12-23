import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {accessPointInput, collectPages, efsRequest, errorText, fileSystemInput, fileSystemRows, latestGuard,
  loadDetailLists, mountTargetInput, newToken, parseBody, stateType} from './efs-file-systems.mjs';

// The file systems, access points and mount targets of one Region. Each list loads on its own and
// keeps its own error; a detail load for an earlier selection is aborted and its result dropped.
export default function EFSFileSystems({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [listError, setListError] = useState(null);
  const [listNote, setListNote] = useState(null);
  const [chosen, setChosen] = useState([]);
  const [points, setPoints] = useState([]);
  const [targets, setTargets] = useState([]);
  const [pointError, setPointError] = useState(null);
  const [targetError, setTargetError] = useState(null);
  const [pointsLoading, setPointsLoading] = useState(false);
  const [targetsLoading, setTargetsLoading] = useState(false);
  const [writeFeedback, setWriteFeedback] = useState(null);
  const [writing, setWriting] = useState(false);
  const [confirm, setConfirm] = useState(null);
  const [name, setName] = useState('');
  const [throughput, setThroughput] = useState('bursting');
  const [path, setPath] = useState('');
  const [uid, setUid] = useState('');
  const [gid, setGid] = useState('');
  const [subnet, setSubnet] = useState('');
  const [groups, setGroups] = useState('');
  const [address, setAddress] = useState('');
  const [pickedPoint, setPickedPoint] = useState([]);
  const [pickedTarget, setPickedTarget] = useState([]);
  const lists = useRef(latestGuard());
  const details = useRef(latestGuard());
  const write = useRef(null);
  useEffect(() => () => {
    lists.current.clear(); details.current.clear();
    if (write.current) {write.current.abort(); write.current = null; onPending(false);}
  }, []);
  const call = useCallback(async (method, route, extra, signal) => {
    const {path: url, options} = efsRequest(method, route, region, extra);
    const response = await request(url, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);

  const loadList = async () => {
    const load = lists.current.begin('list');
    setListError(null);
    try {
      const {pages, truncated} = await collectPages(marker => call('GET', '/file-systems', {query: {Marker: marker}}, load.controller.signal), 'NextMarker');
      if (!lists.current.current(load)) return;
      setRows(fileSystemRows(pages));
      setListNote(truncated ? t('More file systems exist than are shown.', '表示しきれない数のファイルシステムがあります。') : null);
    } catch (error) {
      if (lists.current.current(load)) setListError(error.message);
    }
  };
  const loadDetail = id => {
    const load = details.current.begin(id);
    return loadDetailLists(call, id, load.controller.signal, () => details.current.current(load), {
      points: {loading: setPointsLoading, rows: setPoints, error: setPointError},
      targets: {loading: setTargetsLoading, rows: setTargets, error: setTargetError}});
  };
  const clearDetailState = () => {setPointError(null); setTargetError(null); setPointsLoading(false); setTargetsLoading(false);};
  useEffect(() => {loadList();}, [region]);
  const fileSystem = chosen[0];
  const select = items => {
    setChosen(items); setPoints([]); setTargets([]); setPickedPoint([]); setPickedTarget([]); setPointError(null); setTargetError(null);
    if (items[0]) loadDetail(items[0].id);
    else {details.current.clear(); clearDetailState();}
  };
  // A write runs alone, names the selection it was started for and reloads that selection's
  // details only if it is still selected when the write ends.
  async function run(work, success) {
    if (write.current) return;
    const controller = new AbortController();
    write.current = controller; setWriting(true); onPending(true); setWriteFeedback(null); setConfirm(null);
    try {
      const forId = details.current.key();
      await work(controller.signal);
      if (write.current !== controller) return;
      setWriteFeedback({type: 'success', message: success});
      await loadList();
      if (forId && details.current.key() === forId) await loadDetail(forId);
    } catch (error) {
      if (write.current === controller) setWriteFeedback({type: 'error', message: error.message});
    } finally {
      if (write.current === controller) {write.current = null; setWriting(false); onPending(false);}
    }
  }
  const createFileSystem = () => run(async signal => {
    await call('POST', '/file-systems', {body: fileSystemInput(newToken(), name, throughput)}, signal);
    setName('');
  }, t('File system created', 'ファイルシステムを作成しました'));
  const createAccessPoint = id => run(async signal => {
    await call('POST', '/access-points', {body: accessPointInput(newToken(), id, path, uid, gid)}, signal);
    setPath(''); setUid(''); setGid('');
  }, t('Access point created', 'アクセスポイントを作成しました'));
  const createMountTarget = id => run(async signal => {
    await call('POST', '/mount-targets', {body: mountTargetInput(id, subnet, groups, address)}, signal);
    setAddress('');
  }, t('Mount target created', 'マウントターゲットを作成しました'));
  const remove = target => run(async signal => {
    await call('DELETE', target.route, {}, signal);
    if (target.kind === 'fileSystem') {setChosen([]); setPoints([]); setTargets([]); details.current.clear(); clearDetailState();}
    if (target.kind === 'accessPoint') setPickedPoint([]);
    if (target.kind === 'mountTarget') setPickedTarget([]);
  }, t('Deleted', '削除しました'));
  const throughputOptions = ['bursting', 'elastic'].map(value => ({value, label: value}));
  return <Container header={<Header variant="h2" description={t('No NFS endpoint is served: mount targets record an address of a native EC2 subnet and nothing can be mounted.', 'NFS エンドポイントは提供しません。マウントターゲットはネイティブ EC2 サブネットのアドレスを記録するだけで、マウントはできません。')}
    actions={<Button iconName="refresh" disabled={writing} onClick={() => {loadList(); if (fileSystem) loadDetail(fileSystem.id);}}>{t('Refresh', '更新')}</Button>}>{t('Elastic File System', 'Elastic File System')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Name tag (optional)', 'Name タグ（任意）')}><Input value={name} disabled={writing} onChange={({detail}) => setName(detail.value)}/></FormField>
        <FormField label={t('Throughput mode', 'スループットモード')}>
          <Select selectedOption={{value: throughput, label: throughput}} options={throughputOptions} disabled={writing} onChange={({detail}) => setThroughput(detail.selectedOption.value)}/></FormField>
        <Box margin={{top: 'l'}}><Button variant="primary" disabled={writing} onClick={createFileSystem}>{t('Create file system', 'ファイルシステムを作成')}</Button></Box>
      </SpaceBetween>
      {listError && <Alert type="error" header={t('File systems could not be listed', 'ファイルシステムを一覧できませんでした')}>{listError}</Alert>}
      {listNote && <Alert type="warning">{listNote}</Alert>}
      <SelectableTable label={t('File systems', 'ファイルシステム')} rowName={item => item.id} items={rows} selectedItems={chosen} trackBy="id" isItemDisabled={() => writing}
        onSelectionChange={({detail}) => select(detail.selectedItems)}
        header={<Header variant="h3" counter={'(' + rows.length + ')'} actions={<Button disabled={writing || !fileSystem}
          onClick={() => setConfirm({kind: 'fileSystem', id: fileSystem.id, route: '/file-systems/' + fileSystem.id})}>{t('Delete', '削除')}</Button>}>{t('File systems', 'ファイルシステム')}</Header>}
        empty={<Box textAlign="center">{t('No file systems', 'ファイルシステムはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('File system ID', 'ファイルシステム ID'), cell: item => item.id, minWidth: 200},
          {id: 'name', header: t('Name', '名前'), cell: item => item.name || '-', minWidth: 120},
          {id: 'state', header: t('State', '状態'), cell: item => <StatusIndicator type={stateType(item.state)}>{item.state}</StatusIndicator>, minWidth: 120},
          {id: 'throughput', header: t('Throughput', 'スループット'), cell: item => item.throughput, minWidth: 160},
          {id: 'mount', header: t('Mount targets', 'マウントターゲット'), cell: item => item.mountTargets, minWidth: 120},
          {id: 'zone', header: t('One Zone', '1 ゾーン'), cell: item => item.zone || '-', minWidth: 120}]}/>
      {fileSystem && <SpaceBetween size="m">
        {pointError && <Alert type="error" header={t('Access points could not be listed', 'アクセスポイントを一覧できませんでした')}>{pointError}</Alert>}
        <SelectableTable label={t('Access points of ', 'アクセスポイント: ') + fileSystem.id} rowName={item => item.id}
          items={points} loading={pointsLoading} selectedItems={pickedPoint} trackBy="id" isItemDisabled={() => writing}
          onSelectionChange={({detail}) => setPickedPoint(detail.selectedItems)}
          header={<Header variant="h3" counter={'(' + points.length + ')'} actions={<Button disabled={writing || !pickedPoint[0]}
            onClick={() => setConfirm({kind: 'accessPoint', id: pickedPoint[0].id, route: '/access-points/' + pickedPoint[0].id})}>{t('Delete', '削除')}</Button>}>{t('Access points of ', 'アクセスポイント: ') + fileSystem.id}</Header>}
          empty={<Box textAlign="center">{t('No access points', 'アクセスポイントはありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Access point ID', 'アクセスポイント ID'), cell: item => item.id, minWidth: 200},
            {id: 'name', header: t('Name', '名前'), cell: item => item.name || '-', minWidth: 120},
            {id: 'path', header: t('Root directory', 'ルートディレクトリ'), cell: item => item.path, minWidth: 140},
            {id: 'user', header: t('POSIX user', 'POSIX ユーザー'), cell: item => item.user || '-', minWidth: 120}]}/>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Root directory path', 'ルートディレクトリのパス')}><Input value={path} placeholder="/data" disabled={writing} onChange={({detail}) => setPath(detail.value)}/></FormField>
          <FormField label={t('UID', 'UID')}><Input value={uid} disabled={writing} onChange={({detail}) => setUid(detail.value)}/></FormField>
          <FormField label={t('GID', 'GID')}><Input value={gid} disabled={writing} onChange={({detail}) => setGid(detail.value)}/></FormField>
          <Box margin={{top: 'l'}}><Button disabled={writing} onClick={() => createAccessPoint(fileSystem.id)}>{t('Create access point', 'アクセスポイントを作成')}</Button></Box>
        </SpaceBetween>
        {targetError && <Alert type="error" header={t('Mount targets could not be listed', 'マウントターゲットを一覧できませんでした')}>{targetError}</Alert>}
        <SelectableTable label={t('Mount targets of ', 'マウントターゲット: ') + fileSystem.id} rowName={item => item.id}
          items={targets} loading={targetsLoading} selectedItems={pickedTarget} trackBy="id" isItemDisabled={() => writing}
          onSelectionChange={({detail}) => setPickedTarget(detail.selectedItems)}
          header={<Header variant="h3" counter={'(' + targets.length + ')'} actions={<Button disabled={writing || !pickedTarget[0]}
            onClick={() => setConfirm({kind: 'mountTarget', id: pickedTarget[0].id, route: '/mount-targets/' + pickedTarget[0].id})}>{t('Delete', '削除')}</Button>}>{t('Mount targets of ', 'マウントターゲット: ') + fileSystem.id}</Header>}
          empty={<Box textAlign="center">{t('No mount targets', 'マウントターゲットはありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Mount target ID', 'マウントターゲット ID'), cell: item => item.id, minWidth: 200},
            {id: 'subnet', header: t('Subnet', 'サブネット'), cell: item => item.subnet, minWidth: 160},
            {id: 'zone', header: t('Availability Zone', 'アベイラビリティーゾーン'), cell: item => item.zone, minWidth: 140},
            {id: 'ip', header: t('IP address', 'IP アドレス'), cell: item => item.ip, minWidth: 120},
            {id: 'vpc', header: t('VPC', 'VPC'), cell: item => item.vpc, minWidth: 120}]}/>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Subnet ID', 'サブネット ID')}><Input value={subnet} placeholder="subnet-..." disabled={writing} onChange={({detail}) => setSubnet(detail.value)}/></FormField>
          <FormField label={t('Security group IDs (comma separated)', 'セキュリティグループ ID（カンマ区切り）')}><Input value={groups} placeholder="sg-..." disabled={writing} onChange={({detail}) => setGroups(detail.value)}/></FormField>
          <FormField label={t('IP address (optional)', 'IP アドレス（任意）')}><Input value={address} disabled={writing} onChange={({detail}) => setAddress(detail.value)}/></FormField>
          <Box margin={{top: 'l'}}><Button disabled={writing || !subnet || !groups} onClick={() => createMountTarget(fileSystem.id)}>{t('Create mount target', 'マウントターゲットを作成')}</Button></Box>
        </SpaceBetween>
      </SpaceBetween>}
      {writeFeedback && <Alert type={writeFeedback.type}>{writeFeedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={Boolean(confirm)} onDismiss={() => setConfirm(null)} header={t('Delete', '削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(null)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => remove(confirm)}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete ', '削除します: ') + (confirm ? confirm.id : '')}
    </Modal>
  </Container>;
}
