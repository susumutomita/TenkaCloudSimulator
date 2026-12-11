import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {createSelector, fmsAll, fmsCall, fmsResourceTypes, loadAdministrator, loadPolicyDetail, newPolicy, policyRows, writablePolicy} from './firewall-manager.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const emptyView = {id: '', detail: null, error: '', loading: false};

// The default administrator, the Shield Advanced policies of the Region and
// the compliance of the selected policy, each read from the native API. Each
// section keeps its own failure, so one never hides another.
export default function FirewallManager({region, account, request, onSaving}) {
  const {t} = useLocale();
  const [admin, setAdmin] = useState(undefined), [adminError, setAdminError] = useState('');
  const [policies, setPolicies] = useState(null), [listError, setListError] = useState('');
  const [view, setView] = useState(emptyView);
  const [writeError, setWriteError] = useState(''), [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const [name, setName] = useState(''), [resourceType, setResourceType] = useState(fmsResourceTypes[0]), [remediation, setRemediation] = useState(false);
  const selected = useRef('');
  const selector = useMemo(() => createSelector((id, signal) => loadPolicyDetail(request, region, id, account, signal), setView), [request, region, account]);
  useEffect(() => () => selector.stop(), [selector]);
  useEffect(() => {
    const controller = new AbortController();
    // A failed read clears the selection too, so no detail read before it
    // stays under a list that could not be read.
    const forget = () => { selected.current = ''; selector.select(''); };
    setAdmin(undefined); setAdminError(''); setPolicies(null); setListError('');
    loadAdministrator(request, region, controller.signal).then(async found => {
      if (controller.signal.aborted) return;
      setAdmin(found);
      if (!found) { forget(); return; }
      try {
        const listed = await fmsAll(request, region, 'ListPolicies', 'PolicyList', {}, controller.signal);
        if (controller.signal.aborted) return;
        const rows = policyRows(listed.items);
        setPolicies({rows, truncated: listed.truncated});
        if (!rows.some(row => row.id === selected.current)) selected.current = '';
        selector.select(selected.current);
      } catch (cause) { if (!controller.signal.aborted) { forget(); setListError(cause.message); } }
    }, cause => { if (!controller.signal.aborted) { forget(); setAdminError(cause.message); } });
    return () => controller.abort();
  }, [request, region, selector, revision]);

  function choose(id) { selected.current = id; selector.select(id); }
  async function write(done, run) {
    if (busy) return;
    setBusy(true); onSaving?.(true); setWriteError(''); setNotice('');
    try { await run(); setNotice(done); } catch (cause) { setWriteError(cause.message); }
    finally { setBusy(false); onSaving?.(false); setRevision(value => value + 1); }
  }
  const current = writablePolicy(view);
  const detail = view.detail;
  return <Container header={<Header variant="h2" description={t('Shield Advanced policies over local load balancers and CloudFront distributions. Compliance is evaluated on every read.',
    'ローカルのロードバランサーと CloudFront ディストリビューションに対する Shield Advanced ポリシーです。準拠状況は読み取りのたびに評価されます。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Firewall Manager policies', 'Firewall Manager ポリシー')}</Header>}>
    <SpaceBetween size="m">
      {writeError && <Alert type="error" header={t('The change was refused', '変更は拒否されました')}>{writeError}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      {adminError && <Alert type="error" header={t('The administrator could not be read', '管理者を読み取れませんでした')}>{adminError}</Alert>}
      {admin === undefined && !adminError && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {admin === null && <SpaceBetween size="xs">
        <StatusIndicator type="stopped">{t('No default administrator account', 'デフォルト管理者アカウントはありません')}</StatusIndicator>
        <Button variant="primary" disabled={busy} onClick={() => write(t('The default administrator was set.', 'デフォルト管理者を設定しました。'),
          () => fmsCall(request, region, 'AssociateAdminAccount', {AdminAccount: account}))}>
          {t('Set this account as default administrator', 'このアカウントをデフォルト管理者に設定')}</Button></SpaceBetween>}
      {admin && <KeyValuePairs columns={3} items={[
        {label: t('Default administrator', 'デフォルト管理者'), value: exact(admin.account)},
        {label: t('Role status', 'ロールの状態'), value: admin.status},
        {label: t('Administrator', '管理者'), value: <Button disabled={busy} onClick={() => write(t('The administrator was removed with its policies.', '管理者とそのポリシーを削除しました。'),
          () => fmsCall(request, region, 'DisassociateAdminAccount', {}))}>{t('Remove administrator and all policies', '管理者と全ポリシーを削除')}</Button>}]}/>}
      {listError && <Alert type="error" header={t('The policies could not be listed', 'ポリシーを一覧できませんでした')}>{listError}</Alert>}
      {policies?.truncated && <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>}
      {policies && <Table variant="embedded" items={policies.rows} trackBy="id" selectionType="single"
        selectedItems={policies.rows.filter(row => row.id === view.id)} onSelectionChange={event => choose(event.detail.selectedItems[0]?.id || '')}
        ariaLabels={{selectionGroupLabel: t('Policies', 'ポリシー'), itemSelectionLabel: (_, row) => row.name}}
        header={<Header counter={'(' + policies.rows.length + ')'}>{t('Policies', 'ポリシー')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No policies', 'ポリシーはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: row => row.name},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 170, cell: row => row.type},
          {id: 'resource', header: t('Resource type', 'リソースタイプ'), minWidth: 320, cell: row => row.resourceType},
          {id: 'remediation', header: t('Remediation', '自動修復'), minWidth: 130, cell: row => row.remediation ? t('Enabled', '有効') : t('Disabled', '無効')},
          {id: 'id', header: 'ID', minWidth: 300, cell: row => exact(row.id)}]}/>}
      {admin && policies && <SpaceBetween size="xs" direction="horizontal" alignItems="end">
        <FormField label={t('Policy name', 'ポリシー名')}><Input value={name} onChange={event => setName(event.detail.value)}/></FormField>
        <FormField label={t('Resource type', 'リソースタイプ')}><Select selectedOption={{value: resourceType, label: resourceType}}
          options={fmsResourceTypes.map(value => ({value, label: value}))} onChange={event => setResourceType(event.detail.selectedOption.value)}/></FormField>
        <Checkbox checked={remediation} onChange={event => setRemediation(event.detail.checked)}>{t('Protect resources now', '今すぐリソースを保護')}</Checkbox>
        <Button variant="primary" disabled={busy} onClick={() => write(t('The policy was created.', 'ポリシーを作成しました。'),
          async () => { await fmsCall(request, region, 'PutPolicy', {Policy: newPolicy(name, resourceType, remediation)}); setName(''); })}>
          {t('Create Shield Advanced policy', 'Shield Advanced ポリシーを作成')}</Button></SpaceBetween>}
      {view.error && <Alert type="error" header={t('The policy compliance could not be read', 'ポリシーの準拠状況を読み取れませんでした')}>{view.error}</Alert>}
      {view.loading && <StatusIndicator type="loading">{t('Loading compliance', '準拠状況を読み込み中')}</StatusIndicator>}
      {detail && <SpaceBetween size="s">
        <KeyValuePairs columns={3} items={[
          {label: t('Selected policy', '選択中のポリシー'), value: detail.policy.PolicyName},
          {label: t('Compliance', '準拠状況'), value: !detail.inScope ? t('This account is outside the policy scope', 'このアカウントはポリシーの対象外です') :
            <StatusIndicator type={detail.compliance === 'COMPLIANT' ? 'success' : 'warning'}>{detail.compliance}</StatusIndicator>},
          {label: t('Noncompliant resources', '非準拠リソース'), value: detail.inScope ? detail.violatorCount + (detail.limitExceeded ? '+' : '') : '-'}]}/>
        {detail.issues.map(issue => <Alert key={issue.service} type="warning" header={issue.service}>{issue.message}</Alert>)}
        {detail.inScope && <Table variant="embedded" items={detail.violators} trackBy="id"
          header={<Header counter={'(' + detail.violators.length + ')'}>{t('Noncompliant resources', '非準拠リソース')}</Header>}
          empty={<Box textAlign="center" color="inherit">{t('Every in-scope resource is protected', '対象リソースはすべて保護されています')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Resource', 'リソース'), minWidth: 360, cell: row => exact(row.id)},
            {id: 'type', header: t('Resource type', 'リソースタイプ'), minWidth: 300, cell: row => row.type},
            {id: 'reason', header: t('Reason', '理由'), minWidth: 300, cell: row => row.reason}]}/>}
        <SpaceBetween size="xs" direction="horizontal">
          <Button disabled={busy || !current} onClick={() => write(t('The policy was applied with remediation.', '自動修復付きでポリシーを適用しました。'),
            () => fmsCall(request, region, 'PutPolicy', {Policy: {...current, RemediationEnabled: true}}))}>{t('Apply with remediation', '自動修復付きで適用')}</Button>
          <Button disabled={busy || !current} onClick={() => write(t('The policy was deleted.', 'ポリシーを削除しました。'),
            () => fmsCall(request, region, 'DeletePolicy', {PolicyId: current.PolicyId}))}>{t('Delete policy', 'ポリシーを削除')}</Button>
        </SpaceBetween></SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
