import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {detailLoader, firewallRows, nfAll, nfCall, policyRows, subnetMappings} from './network-firewall.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Firewalls of one Region, read and changed through the native API. A firewall
// filters only the requests to a load balancer that route tables send to it.
export default function NetworkFirewalls({region, request, onPending}) {
  const {t} = useLocale();
  const [firewalls, setFirewalls] = useState(null), [policies, setPolicies] = useState([]);
  const [selected, setSelected] = useState(''), [detail, setDetail] = useState(null);
  const [listError, setListError] = useState(''), [detailError, setDetailError] = useState(''), [changeError, setChangeError] = useState('');
  const [name, setName] = useState(''), [policy, setPolicy] = useState(null), [vpc, setVpc] = useState(''), [subnets, setSubnets] = useState('');
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const pending = useRef(null);
  const loader = useMemo(() => detailLoader(request, region, {publish: setDetail, report: setDetailError}), [request, region]);
  useEffect(() => () => { loader.stop(); if (pending.current) { pending.current.abort(); onPending(false); } }, [loader]);

  useEffect(() => {
    const controller = new AbortController();
    setFirewalls(null); setListError('');
    Promise.all([nfAll(request, region, 'ListFirewalls', 'Firewalls', {}, controller.signal),
      nfAll(request, region, 'ListFirewallPolicies', 'FirewallPolicies', {}, controller.signal)])
      .then(([found, foundPolicies]) => {
        if (controller.signal.aborted) return;
        const rows = firewallRows(found.items);
        setFirewalls({rows, truncated: found.truncated || foundPolicies.truncated});
        setPolicies(policyRows(foundPolicies.items));
        setSelected(current => rows.some(row => row.arn === current) ? current : '');
      })
      .catch(cause => { if (!controller.signal.aborted) setListError(cause.message); });
    return () => controller.abort();
  }, [request, region, revision]);

  useEffect(() => { loader.load(selected); }, [loader, selected, revision]);

  async function change(operation, input, after) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); setChangeError('');
    try {
      await nfCall(request, region, operation, input, controller.signal);
      if (!controller.signal.aborted) { after?.(); setRevision(value => value + 1); }
    } catch (cause) {
      if (!controller.signal.aborted) setChangeError(operation + ': ' + cause.message);
    } finally { pending.current = null; setBusy(false); onPending(false); }
  }

  function create() {
    let mappings;
    try { mappings = subnetMappings(subnets); } catch (cause) { setChangeError(cause.message); return; }
    change('CreateFirewall', {FirewallName: name, FirewallPolicyArn: policy?.value || '', VpcId: vpc, SubnetMappings: mappings},
      () => { setName(''); setSubnets(''); });
  }

  // A write uses the detail only while it belongs to the selected firewall.
  const shown = detail && detail.arn === selected ? detail : null;
  return <Container header={<Header variant="h2" description={t('A firewall filters requests from the internet to a load balancer when the route tables of the VPC send them to its endpoints. No other traffic is inspected.',
    'VPC のルートテーブルがエンドポイントへ送る場合に、インターネットからロードバランサーへのリクエストをフィルタリングします。その他のトラフィックは検査されません。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Firewalls', 'ファイアウォール')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error" header={t('Firewall list', 'ファイアウォール一覧')}>{listError}</Alert>}
      {changeError && <Alert type="error" header={t('Change', '変更')}>{changeError}</Alert>}
      {firewalls?.truncated && <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>}
      <SelectableTable label={t('Firewalls', 'ファイアウォール')} rowName={row => row.name}
        variant="embedded" loading={!firewalls && !listError} loadingText={t('Loading', '読み込み中')} items={firewalls?.rows || []} trackBy="arn"
        selectedItems={(firewalls?.rows || []).filter(row => row.arn === selected)}
        onSelectionChange={({detail: d}) => setSelected(d.selectedItems[0]?.arn || '')}
        header={<Header counter={'(' + (firewalls?.rows.length ?? 0) + ')'}>{t('Firewalls', 'ファイアウォール')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No firewalls', 'ファイアウォールはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: row => row.name},
          {id: 'arn', header: 'ARN', minWidth: 360, cell: row => exact(row.arn)}]}/>
      {detailError && <Alert type="error" header={t('Firewall details', 'ファイアウォールの詳細')}>{detailError}</Alert>}
      {shown && <SpaceBetween size="s">
        <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: <StatusIndicator type={shown.status === 'READY' ? 'success' : 'pending'}>{shown.status + ' / ' + shown.sync}</StatusIndicator>},
          {label: t('Firewall policy', 'ファイアウォールポリシー'), value: exact(shown.policy)},
          {label: 'VPC', value: shown.vpc},
          {label: t('Subnets', 'サブネット'), value: shown.subnets.join(', ')},
          {label: t('Delete protection', '削除保護'), value: String(shown.deleteProtection)},
          {label: t('Subnet change protection', 'サブネット変更保護'), value: String(shown.subnetProtection)},
          {label: t('Policy change protection', 'ポリシー変更保護'), value: String(shown.policyProtection)},
          {label: t('Description', '説明'), value: shown.description || '-'}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy} onClick={() => change('UpdateFirewallDeleteProtection',
            {FirewallArn: shown.arn, UpdateToken: shown.token, DeleteProtection: !shown.deleteProtection})}>
            {shown.deleteProtection ? t('Turn off delete protection', '削除保護を解除') : t('Turn on delete protection', '削除保護を有効化')}</Button>
          <Button disabled={busy || shown.deleteProtection} onClick={() => change('DeleteFirewall', {FirewallArn: shown.arn}, () => setSelected(''))}>
            {t('Delete firewall', 'ファイアウォールを削除')}</Button>
        </SpaceBetween>
      </SpaceBetween>}
      <Header variant="h3">{t('Create firewall', 'ファイアウォールを作成')}</Header>
      <ColumnLayout columns={2}>
        <FormField label={t('Firewall name', 'ファイアウォール名')}><Input value={name} onChange={({detail: d}) => setName(d.value)}/></FormField>
        <FormField label={t('Firewall policy', 'ファイアウォールポリシー')}><Select selectedOption={policy} placeholder={t('Choose a policy', 'ポリシーを選択')}
          options={policies.map(row => ({label: row.name, value: row.arn}))} onChange={({detail: d}) => setPolicy(d.selectedOption)}/></FormField>
        <FormField label="VPC ID"><Input value={vpc} onChange={({detail: d}) => setVpc(d.value)} placeholder="vpc-0a1b2c3d"/></FormField>
        <FormField label={t('Subnet IDs', 'サブネット ID')}><Input value={subnets} onChange={({detail: d}) => setSubnets(d.value)} placeholder="subnet-0a1, subnet-0b2"/></FormField>
      </ColumnLayout>
      <Button variant="primary" disabled={busy || !name || !policy || !vpc} onClick={create}>{t('Create firewall', 'ファイアウォールを作成')}</Button>
    </SpaceBetween>
  </Container>;
}
