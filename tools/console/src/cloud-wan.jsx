import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {cwanCall, cwanErrorMessages, cwanErrorState, cwanKeep, cwanLoadList, routeRows, segmentEdges} from './cloud-wan.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Policy versions, attachments and routes of one Cloud WAN core network, read
// and changed through the native Network Manager API. Routes are evaluated
// from the LIVE policy; no traffic flows.
export default function CloudWANPanel({region, request, onPending}) {
  const {t} = useLocale();
  const [cores, setCores] = useState(null), [core, setCore] = useState('');
  const [detail, setDetail] = useState(null), [versions, setVersions] = useState(null);
  const [attachments, setAttachments] = useState(null), [pair, setPair] = useState(''), [routes, setRoutes] = useState(null);
  const [errors, setErrors] = useState({}), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const report = (source, message) => setErrors(current => cwanErrorState(current, source, message));
  const pending = useRef(null);
  useEffect(() => () => { if (pending.current) { pending.current.abort(); onPending(false); } }, []);

  useEffect(() => {
    const controller = new AbortController();
    cwanLoadList(request, region, 'cores', '', controller.signal, {report, publish: found => {
      setCores(found); setCore(current => cwanKeep(found.rows, current));
    }});
    return () => controller.abort();
  }, [request, region, revision]);

  useEffect(() => {
    setVersions(null); setAttachments(null); setDetail(null);
    const controller = new AbortController();
    cwanLoadList(request, region, 'versions', core, controller.signal, {report, publish: setVersions});
    cwanLoadList(request, region, 'attachments', core, controller.signal, {report, publish: setAttachments});
    report('core', '');
    if (core) {
      cwanCall(request, region, 'GET', '/core-networks/' + encodeURIComponent(core), {}, undefined, controller.signal)
        .then(output => { if (!controller.signal.aborted) setDetail(output.CoreNetwork || null); },
          cause => { if (!controller.signal.aborted) report('core', cause.message); });
    }
    return () => controller.abort();
  }, [request, region, core, revision]);

  const pairs = segmentEdges(detail);
  const chosen = pairs.find(item => item.value === pair) || pairs[0];
  const global = cores?.rows.find(row => row.id === core)?.global || '';
  useEffect(() => {
    setRoutes(null);
    report('routes', '');
    if (!core || !global || !chosen) return;
    const controller = new AbortController();
    cwanCall(request, region, 'POST', '/global-networks/' + encodeURIComponent(global) + '/network-routes', {},
      {RouteTableIdentifier: {CoreNetworkSegmentEdge: {CoreNetworkId: core, SegmentName: chosen.segment, EdgeLocation: chosen.edge}}}, controller.signal)
      .then(output => { if (!controller.signal.aborted) setRoutes(routeRows(output)); },
        cause => { if (!controller.signal.aborted) report('routes', cause.message); });
    return () => controller.abort();
  }, [request, region, core, global, chosen?.value, revision]);

  async function change(method, path) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); report('change', '');
    try {
      await cwanCall(request, region, method, path, {}, undefined, controller.signal);
      if (!controller.signal.aborted) setRevision(value => value + 1);
    } catch (cause) {
      if (!controller.signal.aborted) report('change', cause.message);
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); onPending(false); }
    }
  }

  const base = '/core-networks/' + encodeURIComponent(core);
  const truncated = list => list?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const options = (cores?.rows || []).map(row => ({value: row.id, label: row.id, description: row.global + (row.description ? ' - ' + row.description : '')}));
  return <Container header={<Header variant="h2" description={t('Routes are evaluated from the LIVE policy on read; no traffic flows and no BGP session exists.',
    'ルートは読み取り時に LIVE ポリシーから計算されます。トラフィックは流れず、BGP セッションもありません。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Cloud WAN', 'Cloud WAN')}</Header>}>
    <SpaceBetween size="m">
      {cwanErrorMessages(errors).map(item => <Alert key={item.source} type="error" header={t(...item.label)}>{item.message}</Alert>)}
      {!cores && !errors.cores && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {truncated(cores)}
      {cores && <FormField label={t('Core network', 'コアネットワーク')}>
        <Select disabled={busy || options.length === 0} selectedOption={options.find(o => o.value === core) || null}
          placeholder={t('No core networks', 'コアネットワークはありません')} options={options}
          onChange={({detail: d}) => { setCore(d.selectedOption.value); setPair(''); }}/></FormField>}
      {versions && <>{truncated(versions)}<Table variant="embedded" wrapLines items={versions.rows} trackBy="id"
        header={<Header counter={'(' + versions.rows.length + ')'}>{t('Policy versions', 'ポリシーバージョン')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No policy versions', 'ポリシーバージョンはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Version', 'バージョン'), minWidth: 90, cell: row => row.id},
          {id: 'alias', header: t('Alias', 'エイリアス'), minWidth: 90, cell: row => row.alias},
          {id: 'state', header: t('Change set state', '変更セットの状態'), minWidth: 180, cell: row => row.state},
          {id: 'execute', header: t('Actions', '操作'), minWidth: 120, cell: row => row.state === 'READY_TO_EXECUTE' && <Button disabled={busy}
            ariaLabel={t('Execute policy version ', '次のポリシーバージョンを実行: ') + row.id}
            onClick={() => change('POST', base + '/core-network-change-sets/' + row.id + '/execute')}>{t('Execute', '実行')}</Button>}]}/></>}
      {attachments && <>{truncated(attachments)}<Table variant="embedded" wrapLines items={attachments.rows} trackBy="id"
        header={<Header counter={'(' + attachments.rows.length + ')'}>{t('Attachments', 'アタッチメント')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No attachments', 'アタッチメントはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: 'ID', minWidth: 200, cell: row => exact(row.id)},
          {id: 'state', header: t('State', '状態'), minWidth: 150, cell: row => row.state},
          {id: 'segment', header: t('Segment', 'セグメント'), minWidth: 100, cell: row => row.segment || '-'},
          {id: 'edge', header: t('Edge location', 'エッジロケーション'), minWidth: 130, cell: row => row.edge},
          {id: 'resource', header: t('Resource', 'リソース'), minWidth: 260, cell: row => exact(row.resource)},
          {id: 'decide', header: t('Actions', '操作'), minWidth: 180, cell: row => row.state === 'PENDING_ATTACHMENT_ACCEPTANCE' && <SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy} ariaLabel={t('Accept attachment ', '次のアタッチメントを承認: ') + row.id}
              onClick={() => change('POST', '/attachments/' + encodeURIComponent(row.id) + '/accept')}>{t('Accept', '承認')}</Button>
            <Button disabled={busy} ariaLabel={t('Reject attachment ', '次のアタッチメントを拒否: ') + row.id}
              onClick={() => change('POST', '/attachments/' + encodeURIComponent(row.id) + '/reject')}>{t('Reject', '拒否')}</Button></SpaceBetween>}]}/></>}
      {detail && <FormField label={t('Segment and edge location', 'セグメントとエッジロケーション')}>
        <Select disabled={busy || pairs.length === 0} selectedOption={chosen ? {value: chosen.value, label: chosen.segment + ' / ' + chosen.edge} : null}
          placeholder={t('No LIVE policy', 'LIVE ポリシーはありません')} options={pairs.map(item => ({value: item.value, label: item.segment + ' / ' + item.edge}))}
          onChange={({detail: d}) => setPair(d.selectedOption.value)}/></FormField>}
      {routes && <Table variant="embedded" wrapLines items={routes} trackBy="key"
        header={<Header counter={'(' + routes.length + ')'}>{t('Routes', 'ルート')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No routes', 'ルートはありません')}</Box>}
        columnDefinitions={[
          {id: 'cidr', header: t('Destination', '宛先'), minWidth: 140, cell: row => row.cidr},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 110, cell: row => row.type},
          {id: 'state', header: t('State', '状態'), minWidth: 100, cell: row => row.state},
          {id: 'destinations', header: t('Targets', 'ターゲット'), minWidth: 260, cell: row => row.destinations || '-'}]}/>}
    </SpaceBetween>
  </Container>;
}
