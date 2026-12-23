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
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {addressRows, collect, defaultZone, diskInput, diskRows, errorText, instanceInput, instanceRows, parseBody, validName, validSize} from './lightsail-records.mjs';

const TARGET = 'Lightsail_20161128.';

export default function LightsailRecords({region, request, onPending}) {
  const {t} = useLocale();
  const [instances, setInstances] = useState([]);
  const [blueprints, setBlueprints] = useState([]);
  const [bundles, setBundles] = useState([]);
  const [chosenInstance, setChosenInstance] = useState([]);
  const [instanceName, setInstanceName] = useState('');
  const [blueprint, setBlueprint] = useState(null);
  const [bundle, setBundle] = useState(null);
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
  // Each list loads on its own, so that an identity that may read only some of
  // them still sees those. Returns the errors of the others.
  async function load(signal) {
    const failed = [];
    const read = async (operation, member, show) => {
      try {
        show(await collect((op, input) => call(op, input, signal), operation, member));
      } catch (error) {
        if (signal.aborted) throw error;
        show([]); failed.push(operation + ': ' + error.message);
      }
    };
    await read('GetInstances', 'instances', rows => setInstances(instanceRows(rows)));
    await read('GetDisks', 'disks', rows => setDisks(diskRows(rows)));
    await read('GetStaticIps', 'staticIps', rows => setIps(addressRows(rows)));
    await read('GetBlueprints', 'blueprints', rows => setBlueprints(rows.map(b => ({value: b.blueprintId, label: b.name, description: b.version}))));
    await read('GetBundles', 'bundles', rows => setBundles(rows.map(b => ({value: b.bundleId, label: b.name, description: b.cpuCount + ' vCPU, ' + b.ramSizeInGb + ' GB'}))));
    setChosenInstance([]); setChosenDisk([]); setChosenIp([]);
    return failed.join(' ');
  }
  const refresh = () => run(async signal => {
    const failed = await load(signal);
    if (failed) throw Error(failed);
  });
  useEffect(() => {setZone(defaultZone(region)); refresh();}, [region]);
  const change = (operation, input, done) => run(async signal => {
    await call(operation, input, signal);
    const failed = await load(signal);
    setFeedback({type: 'success', message: failed ? done + ' ' + failed : done});
  });
  const canCreateDisk = validName(diskName) && validSize(size) && zone.trim() !== '';
  const canCreateInstance = validName(instanceName) && blueprint && bundle && zone.trim() !== '';
  const instance = chosenInstance[0];
  const disk = chosenDisk[0];
  const ip = chosenIp[0];
  // What the confirmation dialog removes: its title, its question, its button and the change.
  const removal = confirm && {
    instance: {title: t('Delete instance', 'インスタンスを削除'), ask: t('Delete instance ', '次のインスタンスを削除します：'), button: t('Delete', '削除'),
      run: () => change('DeleteInstance', {instanceName: confirm.name}, t('Instance deleted', 'インスタンスを削除しました'))},
    disk: {title: t('Delete disk', 'ディスクを削除'), ask: t('Delete disk ', '次のディスクを削除します：'), button: t('Delete', '削除'),
      run: () => change('DeleteDisk', {diskName: confirm.name}, t('Disk deleted', 'ディスクを削除しました'))},
    ip: {title: t('Release static IP', '静的 IP を解放'), ask: t('Release ', '次の静的 IP を解放します：'), button: t('Release', '解放'),
      run: () => change('ReleaseStaticIp', {staticIpName: confirm.name}, t('Static IP released', '静的 IP を解放しました'))}}[confirm.kind];
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('Lightsail instances, disks and static IPs', 'Lightsail のインスタンス、ディスク、静的 IP')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('The simulator stores records only. No virtual machine boots: a created or started instance stays pending. An attachment is a record too, and static IPs are documentation addresses that are never routable.',
        'シミュレーターが保持するのはレコードのみです。仮想マシンは起動せず、作成または開始したインスタンスは pending のままです。アタッチも記録だけで、静的 IP はルーティングされないドキュメント用アドレスです。')}</Box>
      <SelectableTable label={t('Instances', 'インスタンス')} rowName={r => r.name}
        header={<Header variant="h3" counter={'(' + instances.length + ')'}>{t('Instances', 'インスタンス')}</Header>} items={instances} trackBy="name"
        selectedItems={chosenInstance} onSelectionChange={e => setChosenInstance(e.detail.selectedItems)}
        loading={busy && instances.length === 0} loadingText={t('Loading instances', 'インスタンスを読み込み中')}
        empty={<Box textAlign="center">{t('No instances in this Region', 'このリージョンにインスタンスはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'state', header: t('State', '状態'), minWidth: 110, cell: r => r.state},
          {id: 'blueprint', header: t('Blueprint', 'ブループリント'), minWidth: 140, cell: r => r.blueprint},
          {id: 'bundle', header: t('Bundle', 'バンドル'), minWidth: 120, cell: r => r.bundle},
          {id: 'zone', header: t('Availability Zone', 'アベイラビリティーゾーン'), minWidth: 180, cell: r => r.zone},
          {id: 'address', header: t('Static IP address', '静的 IP アドレス'), minWidth: 160, cell: r => r.address || '-'}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Instance name', 'インスタンス名')}><Input value={instanceName} disabled={busy} onChange={e => setInstanceName(e.detail.value)}/></FormField>
        <FormField label={t('Blueprint', 'ブループリント')}><Select options={blueprints} selectedOption={blueprint} disabled={busy}
          placeholder={t('Choose a blueprint', 'ブループリントを選択')} onChange={e => setBlueprint(e.detail.selectedOption)}/></FormField>
        <FormField label={t('Bundle', 'バンドル')}><Select options={bundles} selectedOption={bundle} disabled={busy}
          placeholder={t('Choose a bundle', 'バンドルを選択')} onChange={e => setBundle(e.detail.selectedOption)}/></FormField>
        <FormField label={t('Availability Zone', 'アベイラビリティーゾーン')} description={t('For a new instance or disk', '新しいインスタンスとディスクに使います')}>
          <Input value={zone} disabled={busy} onChange={e => setZone(e.detail.value)}/></FormField>
      </SpaceBetween>
      <SpaceBetween direction="horizontal" size="s">
        <Button variant="primary" disabled={busy || !canCreateInstance}
          onClick={() => change('CreateInstances', instanceInput(instanceName, zone, blueprint.value, bundle.value), t('Instance created; it stays pending', 'インスタンスを作成しました。pending のままです'))}>{t('Create instance', 'インスタンスを作成')}</Button>
        <Button disabled={busy || instance?.state !== 'stopped'}
          onClick={() => change('StartInstance', {instanceName: instance.name}, t('Start requested; the instance stays pending', '開始を要求しました。インスタンスは pending のままです'))}>{t('Start', '開始')}</Button>
        <Button disabled={busy || instance?.state !== 'pending'}
          onClick={() => change('StopInstance', {instanceName: instance.name}, t('Instance stopped', 'インスタンスを停止しました'))}>{t('Stop', '停止')}</Button>
        <Button disabled={busy || !instance} onClick={() => setConfirm({kind: 'instance', name: instance.name})}>{t('Delete instance', 'インスタンスを削除')}</Button>
      </SpaceBetween>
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
          {id: 'attached', header: t('Attached to', 'アタッチ先'), minWidth: 140, cell: r => r.attached || '-'}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Disk name', 'ディスク名')}><Input value={diskName} disabled={busy} onChange={e => setDiskName(e.detail.value)}/></FormField>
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
          {id: 'attached', header: t('Attached to', 'アタッチ先'), minWidth: 140, cell: r => r.attached || '-'}]}/>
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
      header={removal?.title}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(null)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => removal.run()}>{removal?.button}</Button></SpaceBetween>}>
      {removal && removal.ask + confirm.name}
    </Modal>
  </Container>;
}
