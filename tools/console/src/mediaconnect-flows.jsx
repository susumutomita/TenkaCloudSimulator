import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {flowDetail, flowRows, latestSelection, mcAllFlows, mcCall, mcPort, mcProtocols, toggledStatus} from './mediaconnect-flows.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const flowStatus = status => <StatusIndicator type={status === 'STANDBY' ? 'stopped' : 'error'}>{status}</StatusIndicator>;
const protocolOptions = mcProtocols.map(value => ({value, label: value}));

// AWS Elemental MediaConnect flows of the Region with their sources and
// outputs, read from the native API. Nothing here carries media: a started
// flow is in ERROR, with the reason the service states, until it is stopped.
export default function MediaConnectFlows({region, request}) {
  const {t} = useLocale();
  const [list, setList] = useState(null), [listError, setListError] = useState(''), [listLoading, setListLoading] = useState(true);
  const [revision, setRevision] = useState(0), [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null), [detailError, setDetailError] = useState(''), [detailLoading, setDetailLoading] = useState(false);
  const [detailRevision, setDetailRevision] = useState(0);
  const [busy, setBusy] = useState(false), [writeError, setWriteError] = useState('');
  const [flowName, setFlowName] = useState(''), [sourceName, setSourceName] = useState(''), [sourceProtocol, setSourceProtocol] = useState(protocolOptions[0]);
  const [ingestPort, setIngestPort] = useState('');
  const [outputName, setOutputName] = useState(''), [outputProtocol, setOutputProtocol] = useState(protocolOptions[0]);
  const [destination, setDestination] = useState(''), [outputPort, setOutputPort] = useState('');
  const selection = useRef(latestSelection());
  const current = useRef('');
  current.current = selected;

  useEffect(() => () => selection.current.clear(), []);
  useEffect(() => {
    const controller = new AbortController();
    setListLoading(true); setListError('');
    mcAllFlows(request, region, controller.signal)
      .then(found => { if (!controller.signal.aborted) setList({rows: flowRows(found.items), truncated: found.truncated}); })
      .catch(cause => { if (!controller.signal.aborted) { setList(null); setListError(cause.message); } })
      .finally(() => { if (!controller.signal.aborted) setListLoading(false); });
    return () => controller.abort();
  }, [request, region, revision]);

  useEffect(() => {
    setDetail(null); setDetailError('');
    if (!selected) { selection.current.clear(); setDetailLoading(false); return; }
    const ticket = selection.current.begin(selected);
    setDetailLoading(true);
    mcCall(request, region, 'DescribeFlow', {flowArn: selected}, ticket.controller.signal)
      .then(output => { if (selection.current.current(ticket)) setDetail(flowDetail(output)); })
      .catch(cause => { if (selection.current.current(ticket)) setDetailError(cause.message); })
      .finally(() => { if (selection.current.current(ticket)) setDetailLoading(false); });
  }, [request, region, selected, detailRevision]);

  // write runs one change for the flow it names and refreshes only while
  // that flow is still the selected one.
  async function write(arn, change) {
    if (busy) return;
    setBusy(true); setWriteError('');
    try {
      await change();
      setRevision(value => value + 1);
      if (arn && current.current === arn) setDetailRevision(value => value + 1);
    } catch (cause) {
      setWriteError(cause.message);
    } finally { setBusy(false); }
  }

  const create = () => write('', async () => {
    const source = {name: sourceName, protocol: sourceProtocol.value, ingestPort: mcPort(ingestPort)};
    const output = await mcCall(request, region, 'CreateFlow', {name: flowName, source});
    setFlowName(''); setSourceName(''); setIngestPort('');
    if (output?.flow?.flowArn) setSelected(output.flow.flowArn);
  });
  const arn = detail?.arn === selected ? selected : '';
  const addOutput = () => write(arn, async () => {
    const output = {name: outputName, protocol: outputProtocol.value, destination: destination || undefined, port: mcPort(outputPort)};
    await mcCall(request, region, 'AddFlowOutputs', {flowArn: arn, outputs: [output]});
    setOutputName(''); setDestination(''); setOutputPort('');
  });
  const truncated = list?.truncated &&
    <Alert type="warning">{t('More flows exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Flows are stored configuration. No media is received or sent, so a started flow is in ERROR and never becomes ACTIVE.',
      'フローは保存された設定です。メディアは受信も送信もされないため、開始したフローは ERROR になり、ACTIVE にはなりません。')}
      actions={<Button onClick={() => setRevision(value => value + 1)} disabled={listLoading}>{t('Refresh', '更新')}</Button>}>
      {t('MediaConnect flows', 'MediaConnect フロー')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error" header={t('The flow list failed', 'フロー一覧の取得に失敗しました')}>{listError}</Alert>}
        {writeError && <Alert type="error" header={t('The change failed', '変更に失敗しました')}>{writeError}</Alert>}
        <SpaceBetween direction="horizontal" size="xs" alignItems="end">
          <FormField label={t('Flow name', 'フロー名')}><Input value={flowName} onChange={({detail: change}) => setFlowName(change.value)}/></FormField>
          <FormField label={t('Source name', 'ソース名')}><Input value={sourceName} onChange={({detail: change}) => setSourceName(change.value)}/></FormField>
          <FormField label={t('Source protocol', 'ソースのプロトコル')}><Select selectedOption={sourceProtocol} options={protocolOptions}
            onChange={({detail: change}) => setSourceProtocol(change.selectedOption)}/></FormField>
          <FormField label={t('Ingest port (optional)', '受信ポート (任意)')}><Input value={ingestPort} inputMode="numeric" onChange={({detail: change}) => setIngestPort(change.value)}/></FormField>
          <Button variant="primary" disabled={busy || !flowName || !sourceName} onClick={create}>{t('Create flow', 'フローを作成')}</Button>
        </SpaceBetween>
        {listLoading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
        {truncated}
        {list && <SelectableTable label={t('Flows', 'フロー')} rowName={item => item.name} variant="embedded" items={list.rows} trackBy="arn"
          selectedItems={list.rows.filter(row => row.arn === selected)}
          onSelectionChange={({detail: change}) => setSelected(change.selectedItems[0]?.arn || '')}
          empty={<Box textAlign="center">{t('No flows', 'フローはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
            {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: item => flowStatus(item.status)},
            {id: 'zone', header: t('Availability Zone', 'アベイラビリティーゾーン'), minWidth: 140, cell: item => item.zone}]}/>}
      </SpaceBetween>
    </Container>
    {selected && <Container header={<Header variant="h2" actions={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy || !arn}
        onClick={() => write(arn, () => mcCall(request, region, detail.status === 'STANDBY' ? 'StartFlow' : 'StopFlow', {flowArn: arn}))}>
        {!detail || detail.status === 'STANDBY' ? t('Start flow', 'フローを開始') : t('Stop flow', 'フローを停止')}</Button>
      <Button disabled={busy || !arn}
        onClick={() => write(arn, async () => { await mcCall(request, region, 'DeleteFlow', {flowArn: arn}); setSelected(''); })}>{t('Delete flow', 'フローを削除')}</Button>
    </SpaceBetween>}>
      {t('Flow details', 'フローの詳細')}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error" header={t('The flow details failed', 'フローの詳細の取得に失敗しました')}>{detailError}</Alert>}
        {detailLoading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
        {detail?.errors.length > 0 && <Alert type="error" header={t('The flow is not running', 'フローは動作していません')}>{detail.errors.join(' ')}</Alert>}
        {detail && <KeyValuePairs columns={3} items={[
          {label: t('Status', '状態'), value: flowStatus(detail.status)},
          {label: t('Availability Zone', 'アベイラビリティーゾーン'), value: detail.zone},
          {label: t('Maintenance window (UTC)', 'メンテナンス時間帯 (UTC)'), value: detail.maintenance},
          {label: t('Flow ARN', 'フロー ARN'), value: exact(detail.arn)}]}/>}
        {detail && <Table variant="embedded" items={detail.sources} trackBy="arn"
          header={<Header variant="h3">{t('Sources', 'ソース')}</Header>}
          empty={<Box textAlign="center">{t('No sources', 'ソースはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.name},
            {id: 'protocol', header: t('Protocol', 'プロトコル'), minWidth: 120, cell: item => item.protocol},
            {id: 'port', header: t('Ingest port', '受信ポート'), minWidth: 110, cell: item => item.port},
            {id: 'allowed', header: t('Allowed CIDR', '許可する CIDR'), minWidth: 140, cell: item => item.allowed}]}/>}
        {detail && <Table variant="embedded" items={detail.outputs} trackBy="arn"
          header={<Header variant="h3">{t('Outputs', '出力')}</Header>}
          empty={<Box textAlign="center">{t('No outputs', '出力はありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.name},
            {id: 'protocol', header: t('Protocol', 'プロトコル'), minWidth: 120, cell: item => item.protocol},
            {id: 'destination', header: t('Destination', '送信先'), minWidth: 160, cell: item => item.destination},
            {id: 'status', header: t('Output status', '出力の状態'), minWidth: 120, cell: item => item.status},
            {id: 'actions', header: t('Actions', '操作'), minWidth: 200, cell: item => <SpaceBetween direction="horizontal" size="xs">
              <Button variant="inline-link" disabled={busy || !arn}
                onClick={() => write(arn, () => mcCall(request, region, 'UpdateFlowOutput', {flowArn: arn, outputArn: item.arn, outputStatus: toggledStatus(item.status)}))}>
                {item.status === 'ENABLED' ? t('Disable', '無効化') : t('Enable', '有効化')}</Button>
              <Button variant="inline-link" disabled={busy || !arn}
                onClick={() => write(arn, () => mcCall(request, region, 'RemoveFlowOutput', {flowArn: arn, outputArn: item.arn}))}>{t('Remove', '削除')}</Button>
            </SpaceBetween>}]}/>}
        {detail && <SpaceBetween direction="horizontal" size="xs" alignItems="end">
          <FormField label={t('Output name', '出力名')}><Input value={outputName} onChange={({detail: change}) => setOutputName(change.value)}/></FormField>
          <FormField label={t('Output protocol', '出力のプロトコル')}><Select selectedOption={outputProtocol} options={protocolOptions}
            onChange={({detail: change}) => setOutputProtocol(change.selectedOption)}/></FormField>
          <FormField label={t('Destination IPv4 (optional)', '送信先 IPv4 (任意)')}><Input value={destination} onChange={({detail: change}) => setDestination(change.value)}/></FormField>
          <FormField label={t('Port (optional)', 'ポート (任意)')}><Input value={outputPort} inputMode="numeric" onChange={({detail: change}) => setOutputPort(change.value)}/></FormField>
          <Button disabled={busy || !arn || !outputName} onClick={addOutput}>{t('Add output', '出力を追加')}</Button>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
