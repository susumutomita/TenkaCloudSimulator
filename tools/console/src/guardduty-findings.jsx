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
import {GUARDDUTY_SAMPLE_TYPES, accountIdValid, detectorPath, emailValid, errorMessage, findingRows, listFindingsBody,
  memberRows, membersQuery, pageTokens, parseBody, unprocessed} from './guardduty-findings.mjs';

export default function GuardDutyFindings({region, request}) {
  const {t} = useLocale();
  const [detector, setDetector] = useState(null);
  const [findings, setFindings] = useState([]);
  const [selected, setSelected] = useState([]);
  const [archived, setArchived] = useState('false');
  const [findingPage, setFindingPage] = useState({tokens: [''], index: 0});
  const [members, setMembers] = useState([]);
  const [chosenMembers, setChosenMembers] = useState([]);
  const [memberPage, setMemberPage] = useState({tokens: [''], index: 0});
  const [sampleType, setSampleType] = useState(GUARDDUTY_SAMPLE_TYPES[0]);
  const [account, setAccount] = useState('');
  const [email, setEmail] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => {load(); return () => {if (active.current) {active.current.abort(); active.current = null;}};}, []);
  async function send(method, path, body) {
    const controller = new AbortController();
    active.current = controller; setBusy(true); setFeedback(null);
    try {
      const response = await request(path, {method, signal: controller.signal,
        headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'guardduty', 'X-Simulator-Region': region},
        body: body === undefined ? undefined : JSON.stringify(body)});
      const result = parseBody(await response.text());
      if (!response.ok) throw Error(errorMessage(result, response.status));
      return active.current === controller ? result : null;
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
      return null;
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }
  async function load() {
    const result = await send('GET', '/detector');
    const id = result?.detectorIds?.[0];
    if (!id) {setDetector(null); return;}
    setDetector(id);
    await loadFindings(id, archived, [''], 0);
    await loadMembers(id, [''], 0);
  }
  async function loadFindings(id, filter, tokens, index) {
    const listed = await send('POST', detectorPath(id, '/findings'), listFindingsBody(filter, tokens[index]));
    if (!listed) return;
    const ids = listed.findingIds || [];
    const got = ids.length ? await send('POST', detectorPath(id, '/findings/get'), {findingIds: ids}) : {findings: []};
    if (!got) return;
    setFindings(findingRows(ids, got)); setSelected([]);
    setFindingPage({tokens: pageTokens(tokens, index, listed.nextToken), index});
  }
  async function loadMembers(id, tokens, index) {
    const listed = await send('GET', detectorPath(id, '/member' + membersQuery(tokens[index])));
    if (!listed) return;
    setMembers(memberRows(listed)); setChosenMembers([]);
    setMemberPage({tokens: pageTokens(tokens, index, listed.nextToken), index});
  }
  async function generate() {
    if (await send('POST', detectorPath(detector, '/findings/create'), {findingTypes: [sampleType]}) === null) return;
    await loadFindings(detector, archived, [''], 0);
    setFeedback({type: 'success', message: t('Sample finding generated', 'サンプル検出結果を生成しました')});
  }
  async function mark(action) {
    if (await send('POST', detectorPath(detector, '/findings/' + action), {findingIds: selected.map(row => row.id)}) === null) return;
    await loadFindings(detector, archived, findingPage.tokens, findingPage.index);
  }
  async function addMember() {
    const result = await send('POST', detectorPath(detector, '/member'), {accountDetails: [{accountId: account, email}]});
    if (!result) return;
    setAccount(''); setEmail('');
    await loadMembers(detector, [''], 0);
    const skipped = unprocessed(result);
    setFeedback(skipped.length ? {type: 'warning', message: skipped.join('; ')} : {type: 'success', message: t('Member account added', 'メンバーアカウントを追加しました')});
  }
  async function deleteMembers() {
    const result = await send('POST', detectorPath(detector, '/member/delete'), {accountIds: chosenMembers.map(row => row.accountId)});
    if (!result) return;
    await loadMembers(detector, [''], 0);
    const skipped = unprocessed(result);
    if (skipped.length) setFeedback({type: 'warning', message: skipped.join('; ')});
  }
  const typeOptions = GUARDDUTY_SAMPLE_TYPES.map(value => ({value, label: value}));
  if (!detector) return <SpaceBetween size="m">
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    <Alert type="info" action={<Button disabled={busy} onClick={load}>{t('Refresh', '更新')}</Button>}>
      {t('Create a detector in this Region to manage findings and member accounts.', 'このリージョンで検出器を作成すると、検出結果とメンバーアカウントを管理できます。')}</Alert>
  </SpaceBetween>;
  return <SpaceBetween size="m">
    <Alert type="info">{t('No data source is monitored. Every finding is a sample finding that you generate; filters with the Archive action archive matching new findings.',
      'データソースは監視しません。検出結果はすべて生成したサンプルです。アーカイブ動作のフィルターは、一致する新しい検出結果をアーカイブします。')}</Alert>
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    <Container header={<Header variant="h2" description={t('Detector', '検出器') + ' ' + detector}
      actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy || !selected.length} onClick={() => mark('archive')}>{t('Archive', 'アーカイブ')}</Button>
        <Button disabled={busy || !selected.length} onClick={() => mark('unarchive')}>{t('Unarchive', 'アーカイブ解除')}</Button>
        <Button disabled={busy} onClick={() => loadFindings(detector, archived, [''], 0)}>{t('Refresh', '更新')}</Button>
      </SpaceBetween>}>{t('Findings', '検出結果')}</Header>}>
      <SpaceBetween size="m">
        <SegmentedControl selectedId={archived} label={t('Finding status', '検出結果の状態')}
          options={[{id: 'false', text: t('Current', '現在')}, {id: 'true', text: t('Archived', 'アーカイブ済み')}, {id: 'all', text: t('All', 'すべて')}]}
          onChange={({detail}) => {setArchived(detail.selectedId); loadFindings(detector, detail.selectedId, [''], 0);}}/>
        <Table items={findings} trackBy="id" variant="embedded" selectionType="multi" loading={busy}
          selectedItems={selected} onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
          ariaLabels={{selectionGroupLabel: t('Findings', '検出結果'), itemSelectionLabel: (_, row) => row.type, allItemsSelectionLabel: () => t('All findings', 'すべての検出結果')}}
          pagination={<Pagination currentPageIndex={findingPage.index + 1} pagesCount={findingPage.tokens.length} openEnd={false}
            onChange={({detail}) => loadFindings(detector, archived, findingPage.tokens, detail.currentPageIndex - 1)}/>}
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
          <FormField label={' '}><Button variant="primary" disabled={busy} onClick={generate}>{t('Generate sample finding', 'サンプル検出結果を生成')}</Button></FormField>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('Members are added with the status Created. No invitation is sent.', 'メンバーは Created の状態で追加されます。招待は送信されません。')}
      actions={<Button disabled={busy || !chosenMembers.length} onClick={deleteMembers}>{t('Delete members', 'メンバーを削除')}</Button>}>{t('Member accounts', 'メンバーアカウント')}</Header>}>
      <SpaceBetween size="m">
        <Table items={members} trackBy="accountId" variant="embedded" selectionType="multi" loading={busy}
          selectedItems={chosenMembers} onSelectionChange={({detail}) => setChosenMembers(detail.selectedItems)}
          ariaLabels={{selectionGroupLabel: t('Member accounts', 'メンバーアカウント'), itemSelectionLabel: (_, row) => row.accountId, allItemsSelectionLabel: () => t('All members', 'すべてのメンバー')}}
          pagination={<Pagination currentPageIndex={memberPage.index + 1} pagesCount={memberPage.tokens.length} openEnd={false}
            onChange={({detail}) => loadMembers(detector, memberPage.tokens, detail.currentPageIndex - 1)}/>}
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
          <FormField label={' '}><Button disabled={busy || !accountIdValid(account) || !emailValid(email)} onClick={addMember}>{t('Add member', 'メンバーを追加')}</Button></FormField>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
