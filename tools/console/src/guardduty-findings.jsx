import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Pagination from '@cloudscape-design/components/pagination';
import SegmentedControl from '@cloudscape-design/components/segmented-control';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GUARDDUTY_SAMPLE_TYPES, accountIdValid, createRequestSlot, detectorPath, emailValid, loadFindingsPage,
  loadMembersPage, runAction} from './guardduty-findings.mjs';

// Each panel owns one request slot and its own feedback, so a request or a
// message in one panel never cancels or hides the other panel's result.
function useSlot(request, region) {
  const [busy, setBusy] = useState(false);
  const slot = useRef(null);
  if (!slot.current) slot.current = createRequestSlot(request, region, setBusy);
  useEffect(() => () => slot.current.abort(), []);
  return [slot.current, busy];
}

function FindingsPanel({detector, region, request}) {
  const {t} = useLocale();
  const [slot, busy] = useSlot(request, region);
  const [rows, setRows] = useState([]);
  const [selected, setSelected] = useState([]);
  const [archived, setArchived] = useState('false');
  const [page, setPage] = useState({tokens: [''], index: 0});
  const [sampleType, setSampleType] = useState(GUARDDUTY_SAMPLE_TYPES[0]);
  const [feedback, setFeedback] = useState([]);
  useEffect(() => {show(archived, [''], 0);}, []);
  function apply(result) {
    if (result.aborted) return;
    if (result.error) {setFeedback([{type: 'error', message: result.error}]); return;}
    setRows(result.rows); setSelected([]); setPage(result.page);
  }
  async function show(filter, tokens, index) {
    setFeedback([]);
    apply(await loadFindingsPage(slot.send, detector, filter, tokens, index));
  }
  async function act(write, reloadTokens, reloadIndex, success) {
    setFeedback([]);
    const outcome = await runAction(write, () => loadFindingsPage(slot.send, detector, archived, reloadTokens, reloadIndex), success);
    if (outcome.aborted) return;
    if (outcome.reloaded) apply(outcome.reloaded);
    setFeedback(outcome.feedback);
  }
  const typeOptions = GUARDDUTY_SAMPLE_TYPES.map(value => ({value, label: value}));
  return <Container header={<Header variant="h2" description={t('Detector', '検出器') + ' ' + detector}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy || !selected.length} onClick={() => act(() => slot.send('POST', detectorPath(detector, '/findings/archive'), {findingIds: selected.map(row => row.id)}), page.tokens, page.index)}>{t('Archive', 'アーカイブ')}</Button>
      <Button disabled={busy || !selected.length} onClick={() => act(() => slot.send('POST', detectorPath(detector, '/findings/unarchive'), {findingIds: selected.map(row => row.id)}), page.tokens, page.index)}>{t('Unarchive', 'アーカイブ解除')}</Button>
      <Button disabled={busy} onClick={() => show(archived, [''], 0)}>{t('Refresh', '更新')}</Button>
    </SpaceBetween>}>{t('Findings', '検出結果')}</Header>}>
    <SpaceBetween size="m">
      {feedback.map(item => <Alert key={item.type + item.message} type={item.type}>{item.message}</Alert>)}
      <SegmentedControl selectedId={archived} label={t('Finding status', '検出結果の状態')}
        options={[{id: 'false', text: t('Current', '現在'), disabled: busy}, {id: 'true', text: t('Archived', 'アーカイブ済み'), disabled: busy}, {id: 'all', text: t('All', 'すべて'), disabled: busy}]}
        onChange={({detail}) => {if (busy) return; setArchived(detail.selectedId); show(detail.selectedId, [''], 0);}}/>
      <Table items={rows} trackBy="id" variant="embedded" selectionType="multi" loading={busy}
        selectedItems={selected} onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
        ariaLabels={{selectionGroupLabel: t('Findings', '検出結果'), itemSelectionLabel: (_, row) => row.type, allItemsSelectionLabel: () => t('All findings', 'すべての検出結果')}}
        pagination={<Pagination disabled={busy} currentPageIndex={page.index + 1} pagesCount={page.tokens.length}
          onChange={({detail}) => show(archived, page.tokens, detail.currentPageIndex - 1)}/>}
        empty={<Box textAlign="center">{t('No findings', '検出結果はありません')}</Box>}
        columnDefinitions={[
          {id: 'type', header: t('Finding type', '検出タイプ'), cell: row => (row.sample ? '[SAMPLE] ' : '') + row.type, minWidth: 260},
          {id: 'severity', header: t('Severity', '重要度'), cell: row => row.level + (row.severity === null ? '' : ' (' + row.severity + ')'), minWidth: 120},
          {id: 'resource', header: t('Resource type', 'リソースタイプ'), cell: row => row.resourceType, minWidth: 130},
          {id: 'archived', header: t('Archived', 'アーカイブ'), cell: row => row.archived ? t('Yes', 'はい') : t('No', 'いいえ'), minWidth: 100},
          {id: 'feedback', header: t('Feedback', 'フィードバック'), cell: row => row.feedback, minWidth: 120},
          {id: 'updated', header: t('Updated', '更新日時'), cell: row => row.updatedAt && <time dateTime={row.updatedAt}>{row.updatedAt}</time>, minWidth: 220}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Sample finding type', 'サンプル検出タイプ')}>
          <Select selectedOption={typeOptions.find(o => o.value === sampleType)} options={typeOptions} disabled={busy}
            onChange={({detail}) => setSampleType(detail.selectedOption.value)}/></FormField>
        <FormField label={' '}><Button variant="primary" disabled={busy}
          onClick={() => act(() => slot.send('POST', detectorPath(detector, '/findings/create'), {findingTypes: [sampleType]}), [''], 0,
            t('Sample finding generated', 'サンプル検出結果を生成しました'))}>{t('Generate sample finding', 'サンプル検出結果を生成')}</Button></FormField>
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}

function MembersPanel({detector, region, request}) {
  const {t} = useLocale();
  const [slot, busy] = useSlot(request, region);
  const [rows, setRows] = useState([]);
  const [chosen, setChosen] = useState([]);
  const [page, setPage] = useState({tokens: [''], index: 0});
  const [account, setAccount] = useState('');
  const [email, setEmail] = useState('');
  const [feedback, setFeedback] = useState([]);
  useEffect(() => {show([''], 0);}, []);
  function apply(result) {
    if (result.aborted) return;
    if (result.error) {setFeedback([{type: 'error', message: result.error}]); return;}
    setRows(result.rows); setChosen([]); setPage(result.page);
  }
  async function show(tokens, index) {
    setFeedback([]);
    apply(await loadMembersPage(slot.send, detector, tokens, index));
  }
  async function act(write, success) {
    setFeedback([]);
    const outcome = await runAction(write, () => loadMembersPage(slot.send, detector, [''], 0), success);
    if (outcome.aborted) return;
    if (outcome.reloaded) apply(outcome.reloaded);
    setFeedback(outcome.feedback);
    return outcome;
  }
  async function add() {
    const outcome = await act(() => slot.send('POST', detectorPath(detector, '/member'), {accountDetails: [{accountId: account, email}]}),
      t('Member account added', 'メンバーアカウントを追加しました'));
    if (outcome?.written?.ok) {setAccount(''); setEmail('');}
  }
  return <Container header={<Header variant="h2" description={t('Members are added with the status Created. No invitation is sent.', 'メンバーは Created の状態で追加されます。招待は送信されません。')}
    actions={<Button disabled={busy || !chosen.length} onClick={() => act(() => slot.send('POST', detectorPath(detector, '/member/delete'), {accountIds: chosen.map(row => row.accountId)}))}>{t('Delete members', 'メンバーを削除')}</Button>}>{t('Member accounts', 'メンバーアカウント')}</Header>}>
    <SpaceBetween size="m">
      {feedback.map(item => <Alert key={item.type + item.message} type={item.type}>{item.message}</Alert>)}
      <Table items={rows} trackBy="accountId" variant="embedded" selectionType="multi" loading={busy}
        selectedItems={chosen} onSelectionChange={({detail}) => setChosen(detail.selectedItems)}
        ariaLabels={{selectionGroupLabel: t('Member accounts', 'メンバーアカウント'), itemSelectionLabel: (_, row) => row.accountId, allItemsSelectionLabel: () => t('All members', 'すべてのメンバー')}}
        pagination={<Pagination disabled={busy} currentPageIndex={page.index + 1} pagesCount={page.tokens.length}
          onChange={({detail}) => show(page.tokens, detail.currentPageIndex - 1)}/>}
        empty={<Box textAlign="center">{t('No member accounts', 'メンバーアカウントはありません')}</Box>}
        columnDefinitions={[
          {id: 'account', header: t('Account ID', 'アカウント ID'), cell: row => row.accountId, minWidth: 140},
          {id: 'email', header: t('Email', 'メール'), cell: row => row.email, minWidth: 200},
          {id: 'status', header: t('Status', '状態'), cell: row => row.status, minWidth: 100},
          {id: 'updated', header: t('Updated', '更新日時'), cell: row => row.updatedAt && <time dateTime={row.updatedAt}>{row.updatedAt}</time>, minWidth: 220}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Account ID', 'アカウント ID')} constraintText={t('12 digits', '12 桁の数字')}>
          <Input value={account} disabled={busy} onChange={({detail}) => setAccount(detail.value)}/></FormField>
        <FormField label={t('Email', 'メール')}>
          <Input value={email} type="email" disabled={busy} onChange={({detail}) => setEmail(detail.value)}/></FormField>
        <FormField label={' '}><Button disabled={busy || !accountIdValid(account) || !emailValid(email)} onClick={add}>{t('Add member', 'メンバーを追加')}</Button></FormField>
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}

export default function GuardDutyFindings({region, request}) {
  const {t} = useLocale();
  const [slot, busy] = useSlot(request, region);
  const [detector, setDetector] = useState(undefined);
  const [error, setError] = useState(null);
  useEffect(() => {load();}, []);
  async function load() {
    setError(null);
    const listed = await slot.send('GET', '/detector');
    if (listed.aborted) return;
    if (!listed.ok) {setError(listed.error); return;}
    setDetector(listed.data.detectorIds?.[0] || null);
  }
  const refresh = <Button disabled={busy} onClick={load}>{t('Refresh', '更新')}</Button>;
  if (error) return <Alert type="error" action={refresh}>{error}</Alert>;
  if (detector === undefined) return <Box>{t('Loading', '読み込み中')}</Box>;
  if (!detector) return <Alert type="info" action={refresh}>
    {t('Create a detector in this Region to manage findings and member accounts.', 'このリージョンで検出器を作成すると、検出結果とメンバーアカウントを管理できます。')}</Alert>;
  return <SpaceBetween size="m">
    <Alert type="info">{t('Findings are samples that you generate, or results of simulator rules over the CloudTrail events recorded in this Region: a trail that was stopped or deleted, and a bucket whose public access block was turned off. No other data source is read. Filters with the Archive action archive matching new findings.',
      '検出結果は、生成したサンプルか、このリージョンで記録した CloudTrail のイベントに対するシミュレーターのルールの結果です。ルールの対象は、証跡の停止と削除、バケットのパブリックアクセスブロックの無効化です。ほかのデータソースは読みません。アーカイブ動作のフィルターは、一致する新しい検出結果をアーカイブします。')}</Alert>
    <FindingsPanel key={'f' + detector} detector={detector} region={region} request={request}/>
    <MembersPanel key={'m' + detector} detector={detector} region={region} request={request}/>
  </SpaceBetween>;
}
