import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {detailLoader, detailRows, evsCall, formatTime, hostsAnswer, listEnvironments} from './evs-environments.mjs';

// Environments of the Region, the detail of the selected one and its deletion.
// The list, the detail and the delete action each keep their own error, so a
// later success never hides an earlier failure of another section.
export default function EVSEnvironments({region, request, t}) {
  const [environments, setEnvironments] = useState(null);
  const [listError, setListError] = useState('');
  const [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null);
  const [hosts, setHosts] = useState(null);
  const [host, setHost] = useState('');
  const [detailError, setDetailError] = useState('');
  const [action, setAction] = useState(null);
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
      const items = await listEnvironments(request, region, controller.signal);
      if (listing.current === controller) setEnvironments(items);
    } catch (error) {
      if (listing.current === controller && error.name !== 'AbortError') {setEnvironments(current => current || []); setListError(error.message);}
    }
  }, [request, region]);
  useEffect(() => {refresh();}, [refresh]);
  const choose = useCallback(async id => {
    chosen.current = id;
    setSelected(id); setDetail(null); setHosts(null); setHost(''); setDetailError('');
    try {
      const answer = await loader.select(region, id);
      if (!answer || chosen.current !== id) return;
      setDetail(answer.environment);
      const listed = await hostsAnswer(request, region, id);
      if (chosen.current === id) setHosts(listed);
    } catch (error) {
      if (chosen.current === id && error.name !== 'AbortError') setDetailError(error.message);
    }
  }, [loader, request, region]);
  // Deletes the selected environment, or one host of it.
  const remove = async hostName => {
    const id = selected;
    setBusy(true); setAction(null);
    try {
      await evsCall(request, region, hostName ? 'DeleteEnvironmentHost' : 'DeleteEnvironment', {environmentId: id, ...(hostName && {hostName})});
      setAction({type: 'success', message: hostName ? t('Host deleted: ', 'ホストを削除しました: ') + hostName : t('Environment deleted: ', '環境を削除しました: ') + id});
      if (chosen.current === id) choose(hostName ? id : '');
      await refresh();
    } catch (error) {
      setAction({type: 'error', message: error.message});
    } finally {
      setBusy(false);
    }
  };
  const current = environments?.find(item => item.environmentId === selected);
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={environments ? '(' + environments.length + ')' : undefined}
      actions={<Button iconName="refresh" disabled={busy} onClick={() => refresh()}>{t('Refresh', '更新')}</Button>}
      description={t('A self-deployed environment has its VLAN subnets in the simulator’s Amazon EC2. The simulator has no bare-metal hosts and never deploys VMware Cloud Foundation, so an environment with a VCF version stays CREATING. Create environments with an SDK or the API reference.',
        'Self-deployed の環境は、シミュレーターの Amazon EC2 に VLAN サブネットを持ちます。ベアメタルのホストはなく VMware Cloud Foundation もデプロイされないため、VCF バージョンを指定した環境は CREATING のままです。環境は SDK または API リファレンスから作成してください。')}>
      {t('Elastic VMware Service environments', 'Elastic VMware Service 環境')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error">{listError}</Alert>}
        <SelectableTable label={t('Elastic VMware Service environments', 'Elastic VMware Service 環境')} rowName={item => (item.environmentName || '') + ' ' + item.environmentId}
          items={environments || []} loading={environments === null} trackBy="environmentId" variant="embedded"
          selectedItems={current ? [current] : []} onSelectionChange={e => choose(e.detail.selectedItems[0]?.environmentId || '')}
          empty={t('No environments', '環境はありません')}
          columnDefinitions={[{id: 'id', header: t('Environment ID', '環境 ID'), minWidth: 160, cell: item => item.environmentId},
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.environmentName || '-'},
            {id: 'state', header: t('State', '状態'), minWidth: 110, cell: item => item.environmentState},
            {id: 'version', header: t('VCF version', 'VCF バージョン'), minWidth: 110, cell: item => item.vcfVersion || '-'},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: item => formatTime(item.createdAt)}]}/>
      </SpaceBetween>
    </Container>
    {selected && <Container header={<Header variant="h2"
      actions={<Button disabled={busy || !detail} onClick={() => remove()}>{t('Delete environment', '環境を削除')}</Button>}>{selected}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error">{detailError}</Alert>}
        {!detail && !detailError && <Box>{t('Loading', '読み込み中')}</Box>}
        {detail && <ColumnLayout columns={2} variant="text-grid">{detailRows(detail).map(row =>
          <div key={row.label}><Box variant="awsui-key-label">{row.label}</Box><div style={{overflowWrap: 'anywhere'}}>{row.value}</div></div>)}</ColumnLayout>}
        {hosts?.refused && <Alert type="info" header={t('Hosts and VLANs', 'ホストと VLAN')}>{hosts.refused}</Alert>}
        {hosts?.hosts && <SelectableTable label={t('Hosts', 'ホスト')} rowName={item => item.hostName} items={hosts.hosts} trackBy="hostName" variant="embedded" wrapLines
          header={<Header variant="h3" actions={<Button disabled={busy || !host} onClick={() => remove(host)}>{t('Delete host', 'ホストを削除')}</Button>}>{t('Hosts', 'ホスト')}</Header>}
          selectedItems={hosts.hosts.filter(item => item.hostName === host)} onSelectionChange={e => setHost(e.detail.selectedItems[0]?.hostName || '')}
          empty={t('No hosts', 'ホストはありません')}
          columnDefinitions={[{id: 'name', header: t('Host name', 'ホスト名'), minWidth: 140, cell: item => item.hostName},
            {id: 'state', header: t('State', '状態'), minWidth: 130, cell: item => item.hostState},
            {id: 'type', header: t('Instance type', 'インスタンスタイプ'), minWidth: 140, cell: item => item.instanceType},
            {id: 'details', header: t('State details', '状態の詳細'), minWidth: 260, cell: item => item.stateDetails || '-'}]}/>}
        {hosts?.vlans && <SelectableTable label={t('VLAN subnets', 'VLAN サブネット')} rowName={vlan => vlan.functionName} selectable={false} items={hosts.vlans} trackBy="vlanId" variant="embedded"
          header={<Header variant="h3">{t('VLAN subnets', 'VLAN サブネット')}</Header>}
          columnDefinitions={[{id: 'function', header: 'VLAN', minWidth: 140, cell: vlan => vlan.functionName},
            {id: 'id', header: 'VLAN ID', minWidth: 90, cell: vlan => vlan.vlanId},
            {id: 'cidr', header: 'CIDR', minWidth: 130, cell: vlan => vlan.cidr},
            {id: 'subnet', header: t('Subnet', 'サブネット'), minWidth: 200, cell: vlan => vlan.subnetId},
            {id: 'state', header: t('State', '状態'), minWidth: 110, cell: vlan => vlan.vlanState}]}/>}
      </SpaceBetween>
    </Container>}
    {action && <Alert type={action.type} dismissible onDismiss={() => setAction(null)}>{action.message}</Alert>}
  </SpaceBetween>;
}
