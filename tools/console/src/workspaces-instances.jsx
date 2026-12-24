import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {detailLoader, formatTags, listInstances, parseTags, wsiCall} from './workspaces-instances.mjs';

// WorkSpace Instances of the Region, the state and tags of the selected one,
// and the volume actions. The list, the detail, the launch form and the
// volume form each keep their own error, so a later success never hides an
// earlier failure of another section.
export default function WorkspacesInstances({region, request, t}) {
  const [instances, setInstances] = useState(null);
  const [listError, setListError] = useState('');
  const [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [tags, setTags] = useState('');
  const [launch, setLaunch] = useState(null);
  const [zone, setZone] = useState(region + 'a');
  const [volume, setVolume] = useState('');
  const [device, setDevice] = useState('xvdf');
  const [volumeResult, setVolumeResult] = useState(null);
  const [busy, setBusy] = useState(false);
  const loader = useMemo(() => detailLoader(request), [request]);
  const listing = useRef(null);
  const chosen = useRef('');
  useEffect(() => () => {listing.current?.abort(); loader.cancel();}, [loader]);
  const refresh = useCallback(async () => {
    listing.current?.abort();
    const controller = new AbortController();
    listing.current = controller;
    setListError('');
    try {
      const items = await listInstances(request, region, controller.signal);
      if (listing.current === controller) setInstances(items);
    } catch (error) {
      if (listing.current === controller && error.name !== 'AbortError') {setInstances(current => current || []); setListError(error.message);}
    }
  }, [request, region]);
  useEffect(() => {refresh();}, [refresh]);
  // A new selection clears the previous one's detail and action result; a
  // reload of the same instance after an action keeps the result.
  const choose = useCallback(async (id, reload) => {
    chosen.current = id;
    setSelected(id); setDetailError('');
    if (!reload) {setDetail(null); setVolumeResult(null);}
    try {
      const answer = await loader.select(region, id);
      if (answer && chosen.current === id) setDetail(answer);
    } catch (error) {
      if (chosen.current === id && error.name !== 'AbortError') setDetailError(error.message);
    }
  }, [loader, region]);
  const create = async () => {
    setBusy(true); setLaunch(null);
    try {
      const input = {ManagedInstance: {}};
      const list = parseTags(tags);
      if (list.length) input.Tags = list;
      const output = await wsiCall(request, region, 'CreateWorkspaceInstance', input);
      setLaunch({type: 'success', message: t('Instance created: ', 'インスタンスを作成しました: ') + output.WorkspaceInstanceId});
      setTags('');
      await refresh();
    } catch (error) {
      setLaunch({type: 'error', message: error.message});
    } finally {
      setBusy(false);
    }
  };
  // Every instance action names the instance it was started for; the answer
  // is reported only while that instance is still selected.
  const act = async (operation, input, done) => {
    const id = selected;
    setBusy(true); setVolumeResult(null);
    try {
      const output = await wsiCall(request, region, operation, {...input, ...(id && operation !== 'CreateVolume' && operation !== 'DeleteVolume' ? {WorkspaceInstanceId: id} : {})});
      if (operation === 'CreateVolume' || chosen.current === id) setVolumeResult({type: 'success', message: done(output)});
      if (operation === 'DeleteWorkspaceInstance') await refresh();
      if (id && chosen.current === id) choose(id, true);
    } catch (error) {
      if (operation === 'CreateVolume' || chosen.current === id) setVolumeResult({type: 'error', message: error.message});
    } finally {
      setBusy(false);
    }
  };
  const current = instances?.find(item => item.WorkspaceInstanceId === selected);
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={instances ? '(' + instances.length + ')' : undefined}
      actions={<Button iconName="refresh" disabled={busy} onClick={() => refresh()}>{t('Refresh', '更新')}</Button>}
      description={t('Control-plane records only: no EC2 instance is launched. An instance is ALLOCATING for 3 seconds, then ALLOCATED; a deleted one is DEALLOCATING, then DEALLOCATED.',
        'コントロールプレーンの記録のみです。EC2 インスタンスは起動しません。インスタンスは 3 秒間 ALLOCATING の後 ALLOCATED になり、削除すると DEALLOCATING の後 DEALLOCATED になります。')}>
      {t('WorkSpace Instances', 'WorkSpace インスタンス')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error">{listError}</Alert>}
        <SelectableTable label={t('WorkSpace Instances', 'WorkSpace インスタンス')} rowName={item => item.WorkspaceInstanceId}
          items={instances || []} loading={instances === null} trackBy="WorkspaceInstanceId" variant="embedded"
          selectedItems={current ? [current] : []} onSelectionChange={e => choose(e.detail.selectedItems[0]?.WorkspaceInstanceId || '')}
          empty={t('No instances', 'インスタンスはありません')}
          columnDefinitions={[{id: 'id', header: t('Instance ID', 'インスタンス ID'), minWidth: 220, cell: item => item.WorkspaceInstanceId},
            {id: 'state', header: t('Provision state', 'プロビジョニング状態'), minWidth: 140, cell: item => item.ProvisionState}]}/>
        <FormField label={t('Tags (key=value per line)', 'タグ (1 行に key=value)')}>
          <Textarea value={tags} onChange={e => setTags(e.detail.value)} rows={2}/>
        </FormField>
        <Button disabled={busy} onClick={create}>{t('Create instance', 'インスタンスを作成')}</Button>
        {launch && <Alert type={launch.type} dismissible onDismiss={() => setLaunch(null)}>{launch.message}</Alert>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('Volumes are records with an Availability Zone; the API has no operation that lists them.',
      'ボリュームはアベイラビリティーゾーンだけを持つ記録です。API にボリュームを一覧する操作はありません。')}>{t('Volumes', 'ボリューム')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Availability Zone', 'アベイラビリティーゾーン')}><Input value={zone} onChange={e => setZone(e.detail.value)}/></FormField>
        <Button disabled={busy} onClick={() => act('CreateVolume', {AvailabilityZone: zone}, output => {setVolume(output.VolumeId); return t('Volume created: ', 'ボリュームを作成しました: ') + output.VolumeId;})}>
          {t('Create volume', 'ボリュームを作成')}</Button>
        <FormField label={t('Volume ID', 'ボリューム ID')}><Input value={volume} onChange={e => setVolume(e.detail.value)}/></FormField>
        <Button disabled={busy || !volume} onClick={() => act('DeleteVolume', {VolumeId: volume}, () => t('Volume deleted: ', 'ボリュームを削除しました: ') + volume)}>
          {t('Delete volume', 'ボリュームを削除')}</Button>
        {!selected && volumeResult && <Alert type={volumeResult.type} dismissible onDismiss={() => setVolumeResult(null)}>{volumeResult.message}</Alert>}
      </SpaceBetween>
    </Container>
    {selected && <Container header={<Header variant="h2"
      actions={<Button disabled={busy || !detail} onClick={() => act('DeleteWorkspaceInstance', {}, () => t('Deletion started: ', '削除を開始しました: ') + selected)}>
        {t('Delete instance', 'インスタンスを削除')}</Button>}>{selected}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error">{detailError}</Alert>}
        {!detail && !detailError && <Box>{t('Loading', '読み込み中')}</Box>}
        {detail && <Box>{t('Provision state: ', 'プロビジョニング状態: ')}{detail.state}</Box>}
        {detail && <Box>{t('Tags: ', 'タグ: ')}{formatTags(detail.tags) || '-'}</Box>}
        <FormField label={t('Device', 'デバイス')}><Input value={device} onChange={e => setDevice(e.detail.value)}/></FormField>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || !detail || !volume} onClick={() => act('AssociateVolume', {VolumeId: volume, Device: device}, () => t('Volume associated: ', 'ボリュームを関連付けました: ') + volume)}>
            {t('Associate volume', 'ボリュームを関連付け')}</Button>
          <Button disabled={busy || !detail || !volume} onClick={() => act('DisassociateVolume', {VolumeId: volume}, () => t('Volume disassociated: ', 'ボリュームの関連付けを解除しました: ') + volume)}>
            {t('Disassociate volume', 'ボリュームの関連付けを解除')}</Button>
        </SpaceBetween>
        {volumeResult && <Alert type={volumeResult.type} dismissible onDismiss={() => setVolumeResult(null)}>{volumeResult.message}</Alert>}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
