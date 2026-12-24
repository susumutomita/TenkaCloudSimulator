import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {WorkSpacesView, allowedActions, formatTime} from './workspaces-native.mjs';

// WorkSpaces, directories, bundles and images of one Region, read with the
// native Describe operations, and the Start, Stop and Terminate actions.
export default function WorkSpacesNative({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  useEffect(() => {
    const current = new WorkSpacesView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.loadAll();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const selected = state.workspaces?.find(w => w.WorkspaceId === state.selected);
  const allowed = allowedActions(selected);
  const list = (kind, title, trackBy, columns, selection) => <Container header={<Header variant="h2"
      counter={state[kind] ? '(' + state[kind].length + ')' : undefined}
      actions={<Button iconName="refresh" ariaLabel={t('Refresh ', '再読み込み: ') + title} onClick={() => view.current.load(kind)}/>}>{title}</Header>}>
    <SpaceBetween size="s">
      {state[kind + 'Error'] && <Alert type="error">{state[kind + 'Error']}</Alert>}
      <SelectableTable label={title} rowName={row => row[trackBy]} selectable={!!selection}
        items={state[kind] || []} loading={state[kind] === null} trackBy={trackBy} variant="embedded"
        empty={t('None', 'ありません')} columnDefinitions={columns} {...selection}/>
    </SpaceBetween>
  </Container>;
  return <SpaceBetween size="l">
    <Alert type="info">{t('No desktop, volume or domain controller exists. Registration, import, creation, start, stop and termination settle after two seconds on the simulator clock, and AutoStop WorkSpaces stop only when asked.',
      'デスクトップ、ボリューム、ドメインコントローラーは存在しません。登録、インポート、作成、起動、停止、終了はシミュレーターの時計で 2 秒後に完了し、AutoStop の WorkSpace は指示したときだけ停止します。')}</Alert>
    {list('workspaces', t('WorkSpaces', 'WorkSpaces'), 'WorkspaceId', [
      {id: 'id', header: t('WorkSpace ID', 'WorkSpace ID'), minWidth: 160, cell: w => w.WorkspaceId},
      {id: 'user', header: t('User', 'ユーザー'), minWidth: 120, cell: w => w.UserName},
      {id: 'state', header: t('State', '状態'), minWidth: 120, cell: w => w.State},
      {id: 'mode', header: t('Running mode', '実行モード'), minWidth: 120, cell: w => w.WorkspaceProperties?.RunningMode ?? '-'},
      {id: 'directory', header: t('Directory', 'ディレクトリ'), minWidth: 150, cell: w => w.DirectoryId},
      {id: 'bundle', header: t('Bundle', 'バンドル'), minWidth: 150, cell: w => w.BundleId}],
      {selectedItems: selected ? [selected] : [], isItemDisabled: () => state.acting,
        onSelectionChange: e => view.current.select(e.detail.selectedItems[0]?.WorkspaceId ?? null)})}
    {state.selected && <Container header={<Header variant="h2">{t('WorkSpace ', 'WorkSpace ')}{state.selected}</Header>}>
      <SpaceBetween size="s">
        {state.actionError && <Alert type="error">{state.actionError}</Alert>}
        {state.actionDone && <Alert type="success">{t('Requested: ', '要求しました: ')}{state.actionDone}</Alert>}
        <SpaceBetween direction="horizontal" size="xs">
          {[['StartWorkspaces', t('Start', '起動')], ['StopWorkspaces', t('Stop', '停止')], ['TerminateWorkspaces', t('Terminate', '終了')]].map(([op, label]) =>
            <Button key={op} disabled={state.acting || !allowed.includes(op)} onClick={() => view.current.act(op)}>{label}</Button>)}
        </SpaceBetween>
      </SpaceBetween>
    </Container>}
    {list('directories', t('Directories', 'ディレクトリ'), 'DirectoryId', [
      {id: 'id', header: t('Directory ID', 'ディレクトリ ID'), minWidth: 160, cell: d => d.DirectoryId},
      {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: d => d.WorkspaceDirectoryName ?? '-'},
      {id: 'state', header: t('State', '状態'), minWidth: 120, cell: d => d.State},
      {id: 'type', header: t('Identity type', 'ID の種類'), minWidth: 160, cell: d => d.UserIdentityType ?? '-'},
      {id: 'subnets', header: t('Subnets', 'サブネット'), minWidth: 200, cell: d => (d.SubnetIds ?? []).join(', ') || '-'}])}
    {list('bundles', t('Bundles', 'バンドル'), 'BundleId', [
      {id: 'id', header: t('Bundle ID', 'バンドル ID'), minWidth: 160, cell: b => b.BundleId},
      {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: b => b.Name},
      {id: 'compute', header: t('Compute type', 'コンピューティングタイプ'), minWidth: 140, cell: b => b.ComputeType?.Name ?? '-'},
      {id: 'image', header: t('Image', 'イメージ'), minWidth: 160, cell: b => b.ImageId},
      {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: b => formatTime(b.CreationTime)}])}
    {list('images', t('Images', 'イメージ'), 'ImageId', [
      {id: 'id', header: t('Image ID', 'イメージ ID'), minWidth: 160, cell: i => i.ImageId},
      {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: i => i.Name},
      {id: 'state', header: t('State', '状態'), minWidth: 120, cell: i => i.State},
      {id: 'tenancy', header: t('Tenancy', 'テナンシー'), minWidth: 120, cell: i => i.RequiredTenancy ?? '-'},
      {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: i => formatTime(i.Created)}])}
  </SpaceBetween>;
}
