import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {addressRows, collect, defaultZone, diskInput, diskRows, errorText, parseBody, validName, validSize} from './lightsail-records.mjs';

const TARGET = 'Lightsail_20161128.';

export default function LightsailRecords({region, request, onPending}) {
  const {t} = useLocale();
  const [disks, setDisks] = useState([]);
  const [ips, setIps] = useState([]);
  const [chosenDisk, setChosenDisk] = useState([]);
  const [chosenIp, setChosenIp] = useState([]);
  const [diskName, setDiskName] = useState('');
  const [zone, setZone] = useState(defaultZone(region));
  const [size, setSize] = useState('8');
  const [ipName, setIpName] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(null);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  const call = useCallback(async (operation, input, signal) => {
    const response = await request('/', {method: 'POST', signal, body: JSON.stringify(input),
      headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': TARGET + operation, 'X-Simulator-Region': region}});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null); setConfirm(null);
    try {
      await work(controller.signal);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  async function load(signal) {
    const read = (operation, member) => collect((op, input) => call(op, input, signal), operation, member);
    const [nextDisks, nextIps] = [await read('GetDisks', 'disks'), await read('GetStaticIps', 'staticIps')];
    setDisks(diskRows(nextDisks)); setIps(addressRows(nextIps)); setChosenDisk([]); setChosenIp([]);
  }
  const refresh = () => run(load);
  useEffect(() => {setZone(defaultZone(region)); refresh();}, [region]);
  const change = (operation, input, done) => run(async signal => {
    await call(operation, input, signal);
    await load(signal);
    setFeedback({type: 'success', message: done});
  });
  const canCreateDisk = validName(diskName) && validSize(size) && zone.trim() !== '';
  const disk = chosenDisk[0];
  const ip = chosenIp[0];
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('Lightsail disks and static IPs', 'Lightsail のディスクと静的 IP')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('The simulator stores disk and static IP records only. No instance runs, nothing is attached, and static IPs are documentation addresses that are never routable.',
        'シミュレーターが保持するのはディスクと静的 IP のレコードのみです。インスタンスは動作せず、アタッチもされません。静的 IP はルーティングされないドキュメント用アドレスです。')}</Box>
      <SelectableTable label={t('Disks', 'ディスク')} rowName={r => r.name}
        header={<Header variant="h3" counter={'(' + disks.length + ')'}>{t('Disks', 'ディスク')}</Header>} items={disks} trackBy="name"
        selectedItems={chosenDisk} onSelectionChange={e => setChosenDisk(e.detail.selectedItems)}
        loading={busy && disks.length === 0} loadingText={t('Loading disks', 'ディスクを読み込み中')}
        empty={<Box textAlign="center">{t('No disks in this Region', 'このリージョンにディスクはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'size', header: t('Size (GB)', 'サイズ (GB)'), minWidth: 110, cell: r => r.size},
          {id: 'zone', header: t('Availability Zone', 'アベイラビリティーゾーン'), minWidth: 180, cell: r => r.zone},
          {id: 'state', header: t('State', '状態'), minWidth: 110, cell: r => r.state},
          {id: 'attached', header: t('Attached', 'アタッチ'), minWidth: 110, cell: r => r.attached ? t('Yes', 'はい') : t('No', 'いいえ')}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Disk name', 'ディスク名')}><Input value={diskName} disabled={busy} onChange={e => setDiskName(e.detail.value)}/></FormField>
        <FormField label={t('Availability Zone', 'アベイラビリティーゾーン')}><Input value={zone} disabled={busy} onChange={e => setZone(e.detail.value)}/></FormField>
        <FormField label={t('Size in GB (8-16000)', 'サイズ GB (8-16000)')}><Input value={size} inputMode="numeric" disabled={busy} onChange={e => setSize(e.detail.value)}/></FormField>
      </SpaceBetween>
      <SpaceBetween direction="horizontal" size="s">
        <Button variant="primary" disabled={busy || !canCreateDisk}
          onClick={() => change('CreateDisk', diskInput(diskName, zone, size), t('Disk created', 'ディスクを作成しました'))}>{t('Create disk', 'ディスクを作成')}</Button>
        <Button disabled={busy || !disk} onClick={() => setConfirm({kind: 'disk', name: disk.name})}>{t('Delete disk', 'ディスクを削除')}</Button>
      </SpaceBetween>
      <SelectableTable label={t('Static IPs', '静的 IP')} rowName={r => r.name}
        header={<Header variant="h3" counter={'(' + ips.length + ')'}>{t('Static IPs', '静的 IP')}</Header>} items={ips} trackBy="name"
        selectedItems={chosenIp} onSelectionChange={e => setChosenIp(e.detail.selectedItems)}
        loading={busy && ips.length === 0} loadingText={t('Loading static IPs', '静的 IP を読み込み中')}
        empty={<Box textAlign="center">{t('No static IPs in this Region', 'このリージョンに静的 IP はありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'address', header: t('IP address', 'IP アドレス'), minWidth: 160, cell: r => r.address},
          {id: 'attached', header: t('Attached', 'アタッチ'), minWidth: 110, cell: r => r.attached ? t('Yes', 'はい') : t('No', 'いいえ')}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Static IP name', '静的 IP 名')}><Input value={ipName} disabled={busy} onChange={e => setIpName(e.detail.value)}/></FormField>
      </SpaceBetween>
      <SpaceBetween direction="horizontal" size="s">
        <Button variant="primary" disabled={busy || !validName(ipName)}
          onClick={() => change('AllocateStaticIp', {staticIpName: ipName.trim()}, t('Static IP allocated', '静的 IP を割り当てました'))}>{t('Allocate static IP', '静的 IP を割り当て')}</Button>
        <Button disabled={busy || !ip} onClick={() => setConfirm({kind: 'ip', name: ip.name})}>{t('Release static IP', '静的 IP を解放')}</Button>
      </SpaceBetween>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={!!confirm} onDismiss={() => setConfirm(null)} closeAriaLabel={t('Close', '閉じる')}
      header={confirm?.kind === 'ip' ? t('Release static IP', '静的 IP を解放') : t('Delete disk', 'ディスクを削除')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(null)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => confirm.kind === 'ip'
          ? change('ReleaseStaticIp', {staticIpName: confirm.name}, t('Static IP released', '静的 IP を解放しました'))
          : change('DeleteDisk', {diskName: confirm.name}, t('Disk deleted', 'ディスクを削除しました'))}>{confirm?.kind === 'ip' ? t('Release', '解放') : t('Delete', '削除')}</Button></SpaceBetween>}>
      {(confirm?.kind === 'ip' ? t('Release ', '次の静的 IP を解放します：') : t('Delete disk ', '次のディスクを削除します：')) + (confirm ? confirm.name : '')}
    </Modal>
  </Container>;
}
