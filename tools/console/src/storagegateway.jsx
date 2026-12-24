import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import CopyToClipboard from '@cloudscape-design/components/copy-to-clipboard';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {activationKeyFrom, activationPath, batches, bytesOfGiB, clientToken, collect, errorText, freeDisks, gatewayRows, mountCommand, operationRequest,
  parseBody, PORTS_PATH, selectionGuard, sizeGiB, stateType, validBarcode, validTarget} from './storagegateway.mjs';

const TYPES = ['CACHED', 'VTL', 'FILE_S3', 'STORED'];

/** Gateways of the local appliance with their disks, tapes, cached volumes and NFS file shares. */
export default function StorageGatewayPanel({region, request, onPending}) {
  const {t} = useLocale();
  const [gateways, setGateways] = useState([]);
  const [listError, setListError] = useState('');
  const [chosen, setChosen] = useState([]);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [key, setKey] = useState('');
  const [name, setName] = useState('');
  const [type, setType] = useState('VTL');
  const [barcode, setBarcode] = useState('');
  const [tapeSize, setTapeSize] = useState('100');
  const [target, setTarget] = useState('');
  const [volumeSize, setVolumeSize] = useState('1');
  const [bucket, setBucket] = useState('');
  const [role, setRole] = useState('');
  const active = useRef(null);
  const guard = useRef(selectionGuard());
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  const call = useCallback(async (operation, input, signal) => {
    const {path, options} = operationRequest(operation, region, input);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null); setConfirm(false);
    try {
      await work(controller.signal);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  async function loadGateways(signal) {
    try {
      setGateways(gatewayRows(await collect((op, input) => call(op, input, signal), 'ListGateways', {}, 'Gateways')));
      setListError('');
    } catch (error) {
      setListError(error.message);
      throw error;
    }
  }
  // Load one gateway's detail. A response for a gateway that is no longer selected is dropped.
  async function loadDetail(arn, signal) {
    const ticket = guard.current.begin();
    const send = (op, input) => call(op, input, signal);
    try {
      const info = await send('DescribeGatewayInformation', {GatewayARN: arn});
      const view = {arn, info, disks: [], tapes: [], volumes: [], shares: [], ports: []};
      if (info.GatewayState === 'RUNNING') {
        view.disks = (await send('ListLocalDisks', {GatewayARN: arn})).Disks || [];
        if (info.GatewayType === 'VTL') view.tapes = await collect(send, 'DescribeTapes', {GatewayARN: arn}, 'Tapes');
        if (info.GatewayType === 'CACHED') {
          const listed = await collect(send, 'ListVolumes', {GatewayARN: arn}, 'VolumeInfos');
          if (listed.length) view.volumes = (await send('DescribeCachediSCSIVolumes', {VolumeARNs: listed.map(v => v.VolumeARN)})).CachediSCSIVolumes || [];
        }
        if (info.GatewayType === 'FILE_S3') {
          const listed = await collect(send, 'ListFileShares', {GatewayARN: arn}, 'FileShareInfoList');
          for (const group of batches(listed.map(s => s.FileShareARN), 10)) view.shares.push(...((await send('DescribeNFSFileShares', {FileShareARNList: group})).NFSFileShareInfoList || []));
          // A simulator that opens no ports answers with an error; then there is no command to show.
          const ports = view.shares.length ? await request(PORTS_PATH, {signal}) : null;
          if (ports && ports.ok) view.ports = (await ports.json()).ports;
        }
      }
      if (guard.current.current(ticket)) {setDetail(view); setDetailError('');}
    } catch (error) {
      if (guard.current.current(ticket)) {setDetail(null); setDetailError(error.message);}
      throw error;
    }
  }
  useEffect(() => {run(signal => loadGateways(signal));}, [region]);
  const gateway = chosen[0];
  const select = items => {
    if (active.current) {active.current.abort(); active.current = null; setBusy(false); onPending(false);}
    guard.current.begin();
    setChosen(items); setDetail(null); setDetailError('');
    if (items[0]) run(signal => loadDetail(items[0].arn, signal));
  };
  // Every write names the gateway whose detail is shown, never a newer selection.
  const act = (operation, input, message, reloadList = false) => run(async signal => {
    const arn = detail.arn;
    await call(operation, input, signal);
    setFeedback({type: 'success', message});
    if (reloadList) await loadGateways(signal);
    await loadDetail(arn, signal);
  });
  const getKey = () => run(async signal => {
    const response = await request(activationPath(region), {signal});
    const found = activationKeyFrom(response.url);
    if (!found) throw Error(t('The appliance returned no activation key.', 'アプライアンスがアクティベーションキーを返しませんでした。'));
    setKey(found);
    setFeedback({type: 'success', message: t('Activation key issued; it expires in 30 minutes if unused.', 'アクティベーションキーを発行しました。30 分以内に使わないと失効します。')});
  });
  const activate = () => run(async signal => {
    await call('ActivateGateway', {ActivationKey: key, GatewayName: name, GatewayTimezone: 'GMT', GatewayRegion: region, GatewayType: type}, signal);
    setKey(''); setName('');
    setFeedback({type: 'success', message: t('Gateway activated.', 'ゲートウェイをアクティブ化しました。')});
    await loadGateways(signal);
  });
  const remove = () => run(async signal => {
    await call('DeleteGateway', {GatewayARN: detail.arn}, signal);
    guard.current.begin();
    setChosen([]); setDetail(null);
    setFeedback({type: 'success', message: t('Gateway deleted with its tapes, volumes and file shares.', 'ゲートウェイをテープ、ボリューム、ファイル共有とともに削除しました。')});
    await loadGateways(signal);
  });
  const info = detail && detail.info;
  const running = info && info.GatewayState === 'RUNNING';
  const tapeBytes = bytesOfGiB(tapeSize, 100, 15360);
  const volumeBytes = bytesOfGiB(volumeSize, 1, 32768);
  return <Container header={<Header variant="h2" description={t('Gateways run on the simulator\'s local appliance. NFS clients on this computer can mount a file share, which stores its files in S3. No iSCSI or tape protocol is served, and volumes and tapes hold no data.',
    'ゲートウェイはシミュレーターのローカルアプライアンス上で動作します。このコンピューターの NFS クライアントはファイル共有をマウントでき、ファイルは S3 に保存されます。iSCSI とテープのプロトコルは提供せず、ボリュームとテープはデータを持ちません。')}
    actions={<Button iconName="refresh" disabled={busy} onClick={() => run(async signal => {await loadGateways(signal); if (gateway) await loadDetail(gateway.arn, signal);})}>{t('Refresh', '更新')}</Button>}>
    {t('Storage gateways', 'ストレージゲートウェイ')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <Box margin={{top: 'l'}}><Button disabled={busy} onClick={getKey}>{t('Get activation key', 'アクティベーションキーを取得')}</Button></Box>
        <FormField label={t('Activation key', 'アクティベーションキー')}><Input value={key} disabled={busy} onChange={({detail}) => setKey(detail.value)}/></FormField>
        <FormField label={t('Gateway name', 'ゲートウェイ名')}><Input value={name} disabled={busy} onChange={({detail}) => setName(detail.value)}/></FormField>
        <FormField label={t('Gateway type', 'ゲートウェイタイプ')}><Select selectedOption={{value: type, label: type}} disabled={busy}
          onChange={({detail}) => setType(detail.selectedOption.value)} options={TYPES.map(v => ({value: v, label: v}))}/></FormField>
        <Box margin={{top: 'l'}}><Button variant="primary" disabled={busy || !key || name.trim().length < 2} onClick={activate}>{t('Activate gateway', 'ゲートウェイをアクティブ化')}</Button></Box>
      </SpaceBetween>
      {listError && <Alert type="error">{listError}</Alert>}
      <SelectableTable label={t('Gateways', 'ゲートウェイ')} rowName={item => item.name + ' ' + item.id}
        items={gateways} selectedItems={chosen} onSelectionChange={({detail}) => select(detail.selectedItems)} trackBy="arn"
        header={<Header counter={'(' + gateways.length + ')'}>{t('Gateways', 'ゲートウェイ')}</Header>}
        empty={<Box textAlign="center">{t('No gateways', 'ゲートウェイはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160},
          {id: 'id', header: t('Gateway ID', 'ゲートウェイ ID'), cell: item => item.id, minWidth: 160},
          {id: 'type', header: t('Type', 'タイプ'), cell: item => item.type, minWidth: 120}]}/>
      {detailError && <Alert type="error">{detailError}</Alert>}
      {info && <SpaceBetween size="s">
        <SpaceBetween direction="horizontal" size="s">
          <StatusIndicator type={stateType(info.GatewayState)}>{info.GatewayState}</StatusIndicator>
          {info.GatewayType !== 'FILE_S3' && (running
            ? <Button disabled={busy} onClick={() => act('ShutdownGateway', {GatewayARN: detail.arn}, t('Gateway shut down.', 'ゲートウェイをシャットダウンしました。'))}>{t('Shut down', 'シャットダウン')}</Button>
            : <Button disabled={busy} onClick={() => act('StartGateway', {GatewayARN: detail.arn}, t('Gateway started.', 'ゲートウェイを起動しました。'))}>{t('Start', '起動')}</Button>)}
          <Button disabled={busy || !running} onClick={() => setConfirm(true)}>{t('Delete gateway', 'ゲートウェイを削除')}</Button>
        </SpaceBetween>
        {running && <Table items={detail.disks} trackBy="DiskId" header={<Header variant="h3">{t('Local disks', 'ローカルディスク')}</Header>}
          columnDefinitions={[
            {id: 'id', header: t('Disk ID', 'ディスク ID'), cell: d => d.DiskId, minWidth: 240},
            {id: 'size', header: t('Size (GiB)', 'サイズ (GiB)'), cell: d => sizeGiB(d.DiskSizeInBytes), minWidth: 100},
            {id: 'use', header: t('Allocation', '割り当て'), cell: d => d.DiskAllocationType || '-', minWidth: 140},
            {id: 'add', header: '', cell: d => !d.DiskAllocationType && info.GatewayType !== 'STORED' && freeDisks([d]).length === 1 &&
              <Button disabled={busy} onClick={() => act('AddCache', {GatewayARN: detail.arn, DiskIds: [d.DiskId]}, t('Disk allocated as cache.', 'ディスクをキャッシュに割り当てました。'))}>{t('Use as cache', 'キャッシュに使用')}</Button>, minWidth: 140}]}/>}
        {running && info.GatewayType === 'VTL' && <SpaceBetween size="s">
          <SpaceBetween direction="horizontal" size="s">
            <FormField label={t('Barcode', 'バーコード')}><Input value={barcode} disabled={busy} onChange={({detail}) => setBarcode(detail.value)}/></FormField>
            <FormField label={t('Size (GiB, 100 to 15360)', 'サイズ (GiB、100～15360)')}><Input value={tapeSize} disabled={busy} onChange={({detail}) => setTapeSize(detail.value)}/></FormField>
            <Box margin={{top: 'l'}}><Button disabled={busy || !validBarcode(barcode) || Number.isNaN(tapeBytes)}
              onClick={() => act('CreateTapeWithBarcode', {GatewayARN: detail.arn, TapeBarcode: barcode, TapeSizeInBytes: tapeBytes}, t('Tape created.', 'テープを作成しました。'))}>{t('Create tape', 'テープを作成')}</Button></Box>
          </SpaceBetween>
          <Table items={detail.tapes} trackBy="TapeARN" header={<Header variant="h3" counter={'(' + detail.tapes.length + ')'}>{t('Tapes', 'テープ')}</Header>}
            empty={<Box textAlign="center">{t('No tapes', 'テープはありません')}</Box>}
            columnDefinitions={[
              {id: 'barcode', header: t('Barcode', 'バーコード'), cell: x => x.TapeBarcode, minWidth: 140},
              {id: 'size', header: t('Size (GiB)', 'サイズ (GiB)'), cell: x => sizeGiB(x.TapeSizeInBytes), minWidth: 100},
              {id: 'status', header: t('Status', 'ステータス'), cell: x => <StatusIndicator type={stateType(x.TapeStatus)}>{x.TapeStatus}</StatusIndicator>, minWidth: 140},
              {id: 'delete', header: '', cell: x => <Button disabled={busy} onClick={() => act('DeleteTape', {GatewayARN: detail.arn, TapeARN: x.TapeARN}, t('Tape deleted.', 'テープを削除しました。'))}>{t('Delete', '削除')}</Button>, minWidth: 100}]}/>
        </SpaceBetween>}
        {running && info.GatewayType === 'CACHED' && <SpaceBetween size="s">
          <SpaceBetween direction="horizontal" size="s">
            <FormField label={t('Target name', 'ターゲット名')}><Input value={target} disabled={busy} onChange={({detail}) => setTarget(detail.value)}/></FormField>
            <FormField label={t('Size (GiB, 1 to 32768)', 'サイズ (GiB、1～32768)')}><Input value={volumeSize} disabled={busy} onChange={({detail}) => setVolumeSize(detail.value)}/></FormField>
            <Box margin={{top: 'l'}}><Button disabled={busy || !validTarget(target) || Number.isNaN(volumeBytes)}
              onClick={() => act('CreateCachediSCSIVolume', {GatewayARN: detail.arn, TargetName: target, VolumeSizeInBytes: volumeBytes, NetworkInterfaceId: '127.0.0.1', ClientToken: clientToken()}, t('Volume created.', 'ボリュームを作成しました。'))}>{t('Create volume', 'ボリュームを作成')}</Button></Box>
          </SpaceBetween>
          <Table items={detail.volumes} trackBy="VolumeARN" header={<Header variant="h3" counter={'(' + detail.volumes.length + ')'}>{t('Cached volumes', 'キャッシュ型ボリューム')}</Header>}
            empty={<Box textAlign="center">{t('No volumes', 'ボリュームはありません')}</Box>}
            columnDefinitions={[
              {id: 'id', header: t('Volume ID', 'ボリューム ID'), cell: v => v.VolumeId, minWidth: 140},
              {id: 'target', header: t('Target', 'ターゲット'), cell: v => v.TargetName, minWidth: 140},
              {id: 'size', header: t('Size (GiB)', 'サイズ (GiB)'), cell: v => sizeGiB(v.VolumeSizeInBytes), minWidth: 100},
              {id: 'status', header: t('Status', 'ステータス'), cell: v => <StatusIndicator type={stateType(v.VolumeStatus)}>{v.VolumeStatus}</StatusIndicator>, minWidth: 140},
              {id: 'delete', header: '', cell: v => <Button disabled={busy} onClick={() => act('DeleteVolume', {VolumeARN: v.VolumeARN}, t('Volume deleted.', 'ボリュームを削除しました。'))}>{t('Delete', '削除')}</Button>, minWidth: 100}]}/>
        </SpaceBetween>}
        {running && info.GatewayType === 'FILE_S3' && <SpaceBetween size="s">
          <SpaceBetween direction="horizontal" size="s">
            <FormField label={t('S3 bucket ARN', 'S3 バケット ARN')}><Input value={bucket} disabled={busy} placeholder="arn:aws:s3:::bucket" onChange={({detail}) => setBucket(detail.value)}/></FormField>
            <FormField label={t('IAM role ARN', 'IAM ロール ARN')}><Input value={role} disabled={busy} onChange={({detail}) => setRole(detail.value)}/></FormField>
            <Box margin={{top: 'l'}}><Button disabled={busy || !bucket || !role}
              onClick={() => act('CreateNFSFileShare', {GatewayARN: detail.arn, LocationARN: bucket.trim(), Role: role.trim(), ClientToken: clientToken()}, t('NFS file share created.', 'NFS ファイル共有を作成しました。'))}>{t('Create NFS file share', 'NFS ファイル共有を作成')}</Button></Box>
          </SpaceBetween>
          <Table items={detail.shares} trackBy="FileShareARN" header={<Header variant="h3" counter={'(' + detail.shares.length + ')'}>{t('NFS file shares', 'NFS ファイル共有')}</Header>}
            empty={<Box textAlign="center">{t('No file shares', 'ファイル共有はありません')}</Box>}
            columnDefinitions={[
              {id: 'id', header: t('File share ID', 'ファイル共有 ID'), cell: s => s.FileShareId, minWidth: 160},
              {id: 'path', header: t('Path', 'パス'), cell: s => s.Path, minWidth: 140},
              {id: 'location', header: t('Location', '場所'), cell: s => s.LocationARN, minWidth: 220},
              {id: 'status', header: t('Status', 'ステータス'), cell: s => <StatusIndicator type={stateType(s.FileShareStatus)}>{s.FileShareStatus}</StatusIndicator>, minWidth: 140},
              {id: 'mount', header: t('Mount', 'マウント'), minWidth: 190, cell: s => {
                const command = mountCommand(s, detail.ports);
                return command ? <CopyToClipboard copyButtonText={t('Copy mount command', 'マウントコマンドをコピー')} textToCopy={command}
                  copySuccessText={t('Copied', 'コピーしました')} copyErrorText={t('Could not copy', 'コピーできませんでした')}/> : '-';
              }},
              {id: 'delete', header: '', cell: s => <Button disabled={busy} onClick={() => act('DeleteFileShare', {FileShareARN: s.FileShareARN}, t('File share deleted.', 'ファイル共有を削除しました。'))}>{t('Delete', '削除')}</Button>, minWidth: 100}]}/>
        </SpaceBetween>}
      </SpaceBetween>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete gateway', 'ゲートウェイを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={remove}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete the gateway with its tapes, volumes and file shares. Used barcodes stay used. ', 'ゲートウェイをテープ、ボリューム、ファイル共有とともに削除します。使用済みのバーコードは再利用できません。 ') + (detail ? detail.arn : '')}
    </Modal>
  </Container>;
}
