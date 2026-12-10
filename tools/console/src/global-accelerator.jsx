import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {acceleratorRows, gaAll, gaCall, gaEndpointIds, gaErrorMessages, gaErrorState, gaPortRanges, gaRegion, groupRows, listenerRows} from './global-accelerator.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const regions = ['us-east-1', 'us-west-2', 'ap-northeast-1', 'eu-west-1'];
const token = () => Math.random().toString(36).slice(2) + Date.now().toString(36);

// Listeners and endpoint groups of one standard accelerator, read and changed
// through the native API. Nothing routes traffic and no health check runs.
// Every request goes to us-west-2, the only Region of the Global Accelerator API.
export default function GlobalAcceleratorListeners({request, onPending}) {
  const {t} = useLocale();
  const [accelerators, setAccelerators] = useState(null), [accelerator, setAccelerator] = useState('');
  const [listeners, setListeners] = useState(null), [listener, setListener] = useState('');
  const [groups, setGroups] = useState(null);
  const [ports, setPorts] = useState(''), [protocol, setProtocol] = useState('TCP');
  const [groupRegion, setGroupRegion] = useState('us-east-1'), [endpoints, setEndpoints] = useState('');
  const [errors, setErrors] = useState({}), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const report = (source, message) => setErrors(current => gaErrorState(current, source, message));
  const pending = useRef(null);
  useEffect(() => () => { if (pending.current) { pending.current.abort(); onPending(false); } }, []);

  useEffect(() => {
    const controller = new AbortController();
    report('accelerators', '');
    (async () => {
      const found = await gaAll(request, gaRegion, 'ListAccelerators', 'Accelerators', {}, controller.signal);
      if (controller.signal.aborted) return;
      const rows = acceleratorRows(found.items);
      setAccelerators({rows, truncated: found.truncated});
      if (!rows.some(row => row.arn === accelerator)) setAccelerator(rows[0]?.arn || '');
    })().catch(cause => { if (!controller.signal.aborted) report('accelerators', cause.message); });
    return () => controller.abort();
  }, [request, revision]);

  useEffect(() => {
    setListeners(null);
    report('listeners', '');
    if (!accelerator) return;
    const controller = new AbortController();
    (async () => {
      const found = await gaAll(request, gaRegion, 'ListListeners', 'Listeners', {AcceleratorArn: accelerator}, controller.signal);
      if (controller.signal.aborted) return;
      const rows = listenerRows(found.items);
      setListeners({rows, truncated: found.truncated});
      if (!rows.some(row => row.arn === listener)) setListener(rows[0]?.arn || '');
    })().catch(cause => { if (!controller.signal.aborted) report('listeners', cause.message); });
    return () => controller.abort();
  }, [request, accelerator, revision]);

  useEffect(() => {
    setGroups(null);
    report('groups', '');
    if (!listener) return;
    const controller = new AbortController();
    (async () => {
      const found = await gaAll(request, gaRegion, 'ListEndpointGroups', 'EndpointGroups', {ListenerArn: listener}, controller.signal);
      if (!controller.signal.aborted) setGroups({rows: groupRows(found.items), truncated: found.truncated});
    })().catch(cause => { if (!controller.signal.aborted) report('groups', cause.message); });
    return () => controller.abort();
  }, [request, listener, revision]);

  async function change(operation, input) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); report('change', '');
    try {
      await gaCall(request, gaRegion, operation, input(), controller.signal);
      if (!controller.signal.aborted) setRevision(value => value + 1);
    } catch (cause) {
      if (!controller.signal.aborted) report('change', cause.message);
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); onPending(false); }
    }
  }

  const truncated = list => list?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const options = (accelerators?.rows || []).map(row => ({value: row.arn, label: row.name || row.arn, description: row.arn}));
  return <Container header={<Header variant="h2" description={t('Local configuration only: no address is allocated, no health check runs and no traffic is routed.',
    'ローカル設定のみです。アドレスは割り当てられず、ヘルスチェックは実行されず、トラフィックはルーティングされません。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Listeners and endpoint groups', 'リスナーとエンドポイントグループ')}</Header>}>
    <SpaceBetween size="m">
      {gaErrorMessages(errors).map(item => <Alert key={item.source} type="error" header={t(...item.label)}>{item.message}</Alert>)}
      {!accelerators && !errors.accelerators && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {truncated(accelerators)}
      {accelerators && <FormField label={t('Accelerator', 'アクセラレーター')}>
        <Select disabled={busy || options.length === 0} selectedOption={options.find(o => o.value === accelerator) || null}
          placeholder={t('No standard accelerators', '標準アクセラレーターはありません')} options={options}
          onChange={({detail}) => { setAccelerator(detail.selectedOption.value); setListener(''); }}/></FormField>}
      {listeners && <>{truncated(listeners)}<Table variant="embedded" wrapLines items={listeners.rows} trackBy="arn"
        selectionType="single" selectedItems={listeners.rows.filter(row => row.arn === listener)}
        onSelectionChange={({detail}) => setListener(detail.selectedItems[0]?.arn || '')}
        ariaLabels={{itemSelectionLabel: (_, row) => row.ports, selectionGroupLabel: t('Listeners', 'リスナー')}}
        header={<Header counter={'(' + listeners.rows.length + ')'} actions={<Button disabled={busy || !listener}
          onClick={() => change('DeleteListener', () => ({ListenerArn: listener}))}>{t('Delete listener', 'リスナーを削除')}</Button>}>
          {t('Listeners', 'リスナー')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No listeners', 'リスナーはありません')}</Box>}
        columnDefinitions={[
          {id: 'ports', header: t('Ports', 'ポート'), minWidth: 140, cell: row => row.ports},
          {id: 'protocol', header: t('Protocol', 'プロトコル'), minWidth: 100, cell: row => row.protocol},
          {id: 'affinity', header: t('Client affinity', 'クライアントアフィニティ'), minWidth: 150, cell: row => row.affinity},
          {id: 'arn', header: 'ARN', minWidth: 320, cell: row => exact(row.arn)}]}/>
        <ColumnLayout columns={3}>
          <FormField label={t('Ports or port ranges', 'ポートまたはポート範囲')} constraintText={t('For example 80, 443, 8000-8010', '例: 80, 443, 8000-8010')}>
            <Input value={ports} disabled={busy} onChange={({detail}) => setPorts(detail.value)}/></FormField>
          <FormField label={t('Protocol', 'プロトコル')}><Select disabled={busy} selectedOption={{value: protocol, label: protocol}}
            options={['TCP', 'UDP'].map(value => ({value, label: value}))} onChange={({detail}) => setProtocol(detail.selectedOption.value)}/></FormField>
          <FormField label=" "><Button variant="primary" disabled={busy || !accelerator || !ports.trim()}
            onClick={() => change('CreateListener', () => ({AcceleratorArn: accelerator, PortRanges: gaPortRanges(ports), Protocol: protocol, IdempotencyToken: token()}))}>
            {t('Create listener', 'リスナーを作成')}</Button></FormField>
        </ColumnLayout></>}
      {groups && <>{truncated(groups)}<Table variant="embedded" wrapLines items={groups.rows} trackBy="arn"
        header={<Header counter={'(' + groups.rows.length + ')'}>{t('Endpoint groups', 'エンドポイントグループ')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No endpoint groups', 'エンドポイントグループはありません')}</Box>}
        columnDefinitions={[
          {id: 'region', header: t('Region', 'リージョン'), minWidth: 140, cell: row => row.region},
          {id: 'dial', header: t('Traffic dial (%)', 'トラフィックダイヤル (%)'), minWidth: 150, cell: row => row.dial},
          {id: 'health', header: t('Health check', 'ヘルスチェック'), minWidth: 130, cell: row => row.health},
          {id: 'endpoints', header: t('Endpoints (weight, health)', 'エンドポイント (重み、ヘルス)'), minWidth: 360, cell: row => row.endpoints.length === 0 ? '-' :
            <SpaceBetween size="xxs">{row.endpoints.map(e => <span key={e.id}>{exact(e.id)} ({e.weight}, {e.state})</span>)}</SpaceBetween>},
          {id: 'delete', header: t('Actions', '操作'), minWidth: 110, cell: row => <Button disabled={busy}
            ariaLabel={t('Delete endpoint group in ', '次のエンドポイントグループを削除: ') + row.region}
            onClick={() => change('DeleteEndpointGroup', () => ({EndpointGroupArn: row.arn}))}>{t('Delete', '削除')}</Button>}]}/>
        <ColumnLayout columns={3}>
          <FormField label={t('Endpoint group Region', 'エンドポイントグループのリージョン')}><Select disabled={busy} selectedOption={{value: groupRegion, label: groupRegion}}
            options={regions.map(value => ({value, label: value}))} onChange={({detail}) => setGroupRegion(detail.selectedOption.value)}/></FormField>
          <FormField label={t('Endpoint IDs', 'エンドポイント ID')} constraintText={t('Load balancer ARNs, Elastic IP allocation IDs or EC2 instance IDs; optional',
            'ロードバランサー ARN、Elastic IP 割り当て ID、EC2 インスタンス ID。任意')}>
            <Input value={endpoints} disabled={busy} onChange={({detail}) => setEndpoints(detail.value)}/></FormField>
          <FormField label=" "><Button variant="primary" disabled={busy || !listener}
            onClick={() => change('CreateEndpointGroup', () => ({ListenerArn: listener, EndpointGroupRegion: groupRegion,
              EndpointConfigurations: gaEndpointIds(endpoints), IdempotencyToken: token()}))}>
            {t('Create endpoint group', 'エンドポイントグループを作成')}</Button></FormField>
        </ColumnLayout></>}
    </SpaceBetween>
  </Container>;
}
