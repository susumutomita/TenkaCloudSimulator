import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {WORKFLOW_STATUSES, findingRows, hubAll, hubCall, hubFacts, latestOnly, memberRows, query, standardRows, storeToken, updateOutcome, validAccount,
  workflowUpdate} from './securityhub-findings.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const idle = {loading: false, error: '', rows: null, truncated: false};

// The hub, standards, member records and findings of the Region, each read
// from the native API. Every section keeps its own request and its own error,
// so a success in one never hides a failure in another.
export default function SecurityHubFindings({region, request}) {
  const {t} = useLocale();
  const [hub, setHub] = useState({loading: true, error: '', facts: null, enabled: null});
  const [hubWrite, setHubWrite] = useState({busy: false, error: ''});
  const [standards, setStandards] = useState(idle), [standardWrite, setStandardWrite] = useState({busy: false, error: ''});
  const [members, setMembers] = useState(idle), [memberWrite, setMemberWrite] = useState({busy: false, error: ''}), [account, setAccount] = useState('');
  const [findings, setFindings] = useState({...idle, index: 0, tokens: ['']});
  const [selected, setSelected] = useState(null), [status, setStatus] = useState(WORKFLOW_STATUSES[1]);
  const [workflow, setWorkflow] = useState({busy: false, error: '', done: ''});
  const sections = useRef(null);
  if (!sections.current) sections.current = Object.fromEntries(['hub', 'hubWrite', 'standards', 'standardWrite', 'members', 'memberWrite', 'findings', 'workflow'].map(name => [name, latestOnly()]));
  const call = (method, path, body) => signal => hubCall(request, region, method, path, body, signal);

  async function loadHub() {
    setHub(current => ({...current, loading: true, error: ''}));
    const result = await sections.current.hub.run(call('GET', '/accounts'));
    if (result.stale) return;
    // InvalidAccessException is the answer of a Region whose hub is not enabled.
    if (result.error?.code === 'InvalidAccessException') { setHub({loading: false, error: '', facts: null, enabled: false}); clearLists(); return; }
    if (result.error) { setHub({loading: false, error: result.error.message, facts: null, enabled: null}); clearLists(); return; }
    try { setHub({loading: false, error: '', facts: hubFacts(result.value), enabled: true}); }
    catch (cause) { setHub({loading: false, error: cause.message, facts: null, enabled: null}); clearLists(); return; }
    loadStandards(); loadMembers(); loadFindings(0, ['']);
  }
  function clearLists() {
    for (const name of ['standards', 'members', 'findings']) sections.current[name].cancel();
    setStandards(idle); setMembers(idle); setFindings({...idle, index: 0, tokens: ['']}); setSelected(null);
  }
  async function loadStandards() {
    setStandards(current => ({...current, loading: true, error: ''}));
    const result = await sections.current.standards.run(async signal => {
      const catalogue = await hubAll(token => hubCall(request, region, 'GET', query('/standards', token), undefined, signal), 'Standards');
      const enabled = await hubAll(token => hubCall(request, region, 'POST', '/standards/get', token ? {NextToken: token} : {}, signal), 'StandardsSubscriptions');
      return {rows: standardRows(catalogue.items, enabled.items), truncated: catalogue.truncated || enabled.truncated};
    });
    if (result.stale) return;
    setStandards(result.error ? {...idle, error: result.error.message} : {...idle, ...result.value});
  }
  async function loadMembers() {
    setMembers(current => ({...current, loading: true, error: ''}));
    const result = await sections.current.members.run(async signal => {
      const listed = await hubAll(token => hubCall(request, region, 'GET', query('/members?OnlyAssociated=false', token), undefined, signal), 'Members');
      return {rows: memberRows(listed.items), truncated: listed.truncated};
    });
    if (result.stale) return;
    setMembers(result.error ? {...idle, error: result.error.message} : {...idle, ...result.value});
  }
  // A page change aborts the load of the page before it and clears the
  // selection, so no button can act on a finding of another page. After a
  // workflow update the same page is read again and keeps the selection only
  // if the finding is still on it.
  async function loadFindings(index, tokens, keep) {
    if (!keep) { setSelected(null); setWorkflow({busy: false, error: '', done: ''}); sections.current.workflow.cancel(); }
    setFindings(current => ({...current, loading: true, error: ''}));
    const result = await sections.current.findings.run(async signal => {
      const output = await hubCall(request, region, 'POST', '/findings', {MaxResults: 20, ...(tokens[index] && {NextToken: tokens[index]})}, signal);
      if (!Array.isArray(output.Findings)) throw Error('Invalid AWS Security Hub response: Findings is missing.');
      return {rows: findingRows(output.Findings), tokens: storeToken(tokens, index, output.NextToken)};
    });
    if (result.stale) return;
    if (result.error) { setSelected(null); setFindings({...idle, error: result.error.message, index: 0, tokens: ['']}); return; }
    setFindings({...idle, rows: result.value.rows, index, tokens: result.value.tokens});
    if (keep) setSelected(result.value.rows.find(item => item.key === keep.key) || null);
  }
  useEffect(() => { loadHub(); return () => Object.values(sections.current).forEach(section => section.cancel()); }, [request, region]);

  async function write(section, setState, method, path, body, check, after) {
    setState({busy: true, error: '', done: ''});
    const result = await sections.current[section].run(async signal => { const output = await hubCall(request, region, method, path, body, signal); check?.(output); return output; });
    if (result.stale) return;
    setState({busy: false, error: result.error ? result.error.message : '', done: result.error ? '' : 'done'});
    if (!result.error) after();
  }
  const unprocessed = output => { const first = output.UnprocessedAccounts?.[0]; if (first) throw Error(first.AccountId + ': ' + first.ProcessingResult); };
  const setWorkflowStatus = () => {
    // The identifier is taken from the selection at the moment of the click.
    const row = selected;
    write('workflow', setWorkflow, 'PATCH', '/findings/batchupdate', workflowUpdate(row, status), updateOutcome, () => loadFindings(findings.index, findings.tokens, row));
  };

  const truncated = list => list.truncated && <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const failure = text => text && <Alert type="error">{text}</Alert>;
  const busy = hubWrite.busy || standardWrite.busy || memberWrite.busy || workflow.busy;
  return <Container header={<Header variant="h2" description={t('Security Hub CSPM records only: no security check runs, no account is invited and no event is sent.',
    'Security Hub CSPM の記録のみです。セキュリティチェックは実行されず、アカウントの招待やイベント送信も行われません。')}
    actions={<Button onClick={loadHub} disabled={hub.loading || busy}>{t('Refresh', '更新')}</Button>}>{t('Security Hub', 'Security Hub')}</Header>}>
    <SpaceBetween size="l">
      <SpaceBetween size="xs">
        {failure(hub.error)}{failure(hubWrite.error)}
        {hub.loading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
        {hub.enabled === false && <SpaceBetween size="xs">
          <StatusIndicator type="stopped">{t('Security Hub is not enabled in this Region', 'このリージョンでは Security Hub が有効ではありません')}</StatusIndicator>
          <Button variant="primary" disabled={busy} onClick={() => write('hubWrite', setHubWrite, 'POST', '/accounts', {}, undefined, loadHub)}>
            {t('Enable Security Hub with the default standards', '既定の標準とともに Security Hub を有効化')}</Button></SpaceBetween>}
        {hub.facts && <KeyValuePairs columns={3} items={[
          {label: t('Hub', 'ハブ'), value: exact(hub.facts.arn)}, {label: t('Enabled at (UTC)', '有効化日時 (UTC)'), value: hub.facts.subscribedAt},
          {label: t('Control finding generator', 'コントロール検出結果の生成方式'), value: hub.facts.generator || '-'}]}/>}
        {hub.facts && <Button disabled={busy} onClick={() => write('hubWrite', setHubWrite, 'DELETE', '/accounts', undefined, undefined, loadHub)}>
          {t('Disable Security Hub (removes standards and member records)', 'Security Hub を無効化（標準とメンバー記録を削除）')}</Button>}
      </SpaceBetween>
      {hub.enabled && <SpaceBetween size="xs">
        {failure(standards.error)}{failure(standardWrite.error)}{truncated(standards)}
        <Table variant="embedded" loading={standards.loading} loadingText={t('Loading', '読み込み中')} items={standards.rows || []} trackBy="arn"
          header={<Header variant="h3" counter={standards.rows ? '(' + standards.rows.length + ')' : undefined}>{t('Standards', '標準')}</Header>}
          empty={<Box color="text-body-secondary">{t('No standards', '標準はありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Standard', '標準'), cell: item => item.name, minWidth: 260},
            {id: 'status', header: t('Status', '状態'), cell: item => item.status || t('Not enabled', '無効'), minWidth: 120},
            {id: 'action', header: t('Action', '操作'), minWidth: 140, cell: item => item.subscriptionArn
              ? <Button variant="inline-link" disabled={busy} onClick={() => write('standardWrite', setStandardWrite, 'POST', '/standards/deregister', {StandardsSubscriptionArns: [item.subscriptionArn]}, undefined, loadStandards)}>{t('Disable', '無効化')}</Button>
              : <Button variant="inline-link" disabled={busy} onClick={() => write('standardWrite', setStandardWrite, 'POST', '/standards/register', {StandardsSubscriptionRequests: [{StandardsArn: item.arn}]}, undefined, loadStandards)}>{t('Enable', '有効化')}</Button>}]}/>
      </SpaceBetween>}
      {hub.enabled && <SpaceBetween size="xs">
        {failure(members.error)}{failure(memberWrite.error)}{truncated(members)}
        <Table variant="embedded" loading={members.loading} loadingText={t('Loading', '読み込み中')} items={members.rows || []} trackBy="account"
          header={<Header variant="h3" counter={members.rows ? '(' + members.rows.length + ')' : undefined}
            description={t('Records with the status Created. Invitations are not implemented.', '状態 Created の記録です。招待は実装されていません。')}>{t('Member records', 'メンバー記録')}</Header>}
          empty={<Box color="text-body-secondary">{t('No member records', 'メンバー記録はありません')}</Box>}
          columnDefinitions={[
            {id: 'account', header: t('Account ID', 'アカウント ID'), cell: item => item.account, minWidth: 150},
            {id: 'status', header: t('Status', '状態'), cell: item => item.status, minWidth: 110},
            {id: 'email', header: t('Email', 'メール'), cell: item => item.email || '-', minWidth: 160},
            {id: 'action', header: t('Action', '操作'), minWidth: 120, cell: item =>
              <Button variant="inline-link" disabled={busy} onClick={() => write('memberWrite', setMemberWrite, 'POST', '/members/delete', {AccountIds: [item.account]}, unprocessed, loadMembers)}>{t('Delete', '削除')}</Button>}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Input value={account} disabled={busy} placeholder="111111111111" ariaLabel={t('Member account ID', 'メンバーのアカウント ID')} onChange={({detail}) => setAccount(detail.value)}/>
          <Button disabled={busy || !validAccount(account)} onClick={() => write('memberWrite', setMemberWrite, 'POST', '/members', {AccountDetails: [{AccountId: account.trim()}]}, unprocessed, () => { setAccount(''); loadMembers(); })}>
            {t('Add member record', 'メンバー記録を追加')}</Button>
        </SpaceBetween>
      </SpaceBetween>}
      {hub.enabled && <SpaceBetween size="xs">
        {failure(findings.error)}{failure(workflow.error)}
        {workflow.done && <Alert type="success">{t('The workflow status was updated.', 'ワークフローステータスを更新しました。')}</Alert>}
        <SelectableTable label={t('Findings', '検出結果')} rowName={item => item.title + ' ' + item.id}
          variant="embedded" loading={findings.loading} loadingText={t('Loading', '読み込み中')} items={findings.rows || []} trackBy="key"
          selectedItems={selected ? [selected] : []} isItemDisabled={() => workflow.busy}
          onSelectionChange={({detail}) => { setWorkflow({busy: false, error: '', done: ''}); setSelected(detail.selectedItems[0] || null); }}
          header={<Header variant="h3" description={t('Page', 'ページ') + ' ' + (findings.index + 1) + t(', 20 findings a page, in order of first import', '、1 ページ 20 件、最初のインポート順')}
            actions={<SpaceBetween direction="horizontal" size="xs">
              <Button disabled={findings.loading || workflow.busy || findings.index === 0} onClick={() => loadFindings(findings.index - 1, findings.tokens)}>{t('Previous', '前へ')}</Button>
              <Button disabled={findings.loading || workflow.busy || !findings.tokens[findings.index + 1]} onClick={() => loadFindings(findings.index + 1, findings.tokens)}>{t('Next', '次へ')}</Button>
            </SpaceBetween>}>{t('Findings', '検出結果')}</Header>}
          empty={<Box color="text-body-secondary">{t('No findings', '検出結果はありません')}</Box>}
          columnDefinitions={[
            {id: 'title', header: t('Title', 'タイトル'), cell: item => item.title, minWidth: 220},
            {id: 'severity', header: t('Severity', '重大度'), cell: item => item.severity || '-', minWidth: 120},
            {id: 'workflow', header: t('Workflow', 'ワークフロー'), cell: item => item.workflow || '-', minWidth: 130},
            {id: 'record', header: t('Record state', 'レコード状態'), cell: item => item.recordState || '-', minWidth: 130},
            {id: 'id', header: t('Finding ID', '検出結果 ID'), cell: item => exact(item.id), minWidth: 200}]}/>
        {selected && <SpaceBetween direction="horizontal" size="xs">
          <Select disabled={workflow.busy} selectedOption={{value: status, label: status}} options={WORKFLOW_STATUSES.map(value => ({value, label: value}))}
            ariaLabel={t('Workflow status', 'ワークフローステータス')} onChange={({detail}) => setStatus(detail.selectedOption.value)}/>
          <Button variant="primary" disabled={workflow.busy || findings.loading} onClick={setWorkflowStatus}>{t('Set workflow status of the selected finding', '選択した検出結果のワークフローステータスを設定')}</Button>
        </SpaceBetween>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
