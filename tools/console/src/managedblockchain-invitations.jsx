import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {fetchPage, memberBody, nextPage, send} from './managedblockchain-fabric.mjs';

const blank = {name: '', username: 'admin', password: ''};
const token = () => crypto.randomUUID();

// Invitations for this account (ListInvitations), with RejectInvitation and
// CreateMember for a PENDING one. This panel keeps its own request state and
// message, apart from the networks panel.
export default function ManagedBlockchainInvitations({region, request, onPending}) {
  const {t} = useLocale();
  const [items, setItems] = useState([]);
  const [tokens, setTokens] = useState(['']);
  const [page, setPage] = useState(0);
  const [next, setNext] = useState('');
  const [chosen, setChosen] = useState(null);
  const [form, setForm] = useState(blank);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  const run = useCallback(async (work, done) => {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {
      await work(controller.signal);
      if (active.current === controller && done) setFeedback({type: 'success', message: done});
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }, [onPending]);
  async function load(index, list, signal) {
    const result = await fetchPage(request, region, '/invitations', 'Invitations', list[index], {}, signal);
    if (signal.aborted) return;
    setItems(result.items); setPage(index); setNext(result.next); setTokens(nextPage(list, index, result.next));
  }
  useEffect(() => {run(signal => load(0, [''], signal)); return () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}};}, []);
  const selected = items.find(i => i.InvitationId === chosen);
  const pending = selected && selected.Status === 'PENDING';
  return <Container header={<Header variant="h2" counter={'(' + items.length + (next ? '+' : '') + ')'}
    description={t('Invitations to this account from approved invitation proposals.', '承認された招待提案によるこのアカウントへの招待です。')}>{t('Fabric invitations', 'Fabric 招待')}</Header>}>
    <SpaceBetween size="m">
      <Table items={items} trackBy="InvitationId" selectionType="single" selectedItems={selected ? [selected] : []}
        onSelectionChange={({detail}) => {
          // A request in flight keeps the current choice until it ends.
          if (active.current) return;
          setChosen(detail.selectedItems[0]?.InvitationId || null);
        }}
        loading={busy && !items.length} loadingText={t('Loading', '読み込み中')}
        empty={<Box textAlign="center">{t('No invitations', '招待がありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Invitation ID', '招待 ID'), minWidth: 240, cell: i => i.InvitationId},
          {id: 'network', header: t('Network', 'ネットワーク'), minWidth: 200, cell: i => (i.NetworkSummary?.Name || '') + ' (' + (i.NetworkSummary?.Id || '') + ')'},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: i => i.Status},
          {id: 'expires', header: t('Expires', '期限'), minWidth: 200, cell: i => i.ExpirationDate}]}/>
      <SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy || page === 0} onClick={() => run(signal => load(page - 1, tokens, signal))}>{t('Previous page', '前のページ')}</Button>
        <Button disabled={busy || !next} onClick={() => run(signal => load(page + 1, tokens, signal))}>{t('Next page', '次のページ')}</Button>
        <Button disabled={busy} onClick={() => run(signal => load(page, tokens, signal))}>{t('Refresh', '更新')}</Button>
        <Button disabled={busy || !pending} onClick={() => {
          const id = selected.InvitationId;
          run(async signal => {await send(request, region, '/invitations/' + id, 'DELETE', undefined, signal); await load(page, tokens, signal);}, t('Invitation rejected', '招待を拒否しました'));
        }}>{t('Reject invitation', '招待を拒否')}</Button>
      </SpaceBetween>
      {pending && <SpaceBetween size="s">
        <Header variant="h3">{t('Create member with invitation ', '招待でメンバーを作成: ') + selected.InvitationId}</Header>
        <FormField label={t('Member name', 'メンバー名')}><Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
        <FormField label={t('Administrator user name', '管理者ユーザー名')}><Input value={form.username} disabled={busy} onChange={({detail}) => setForm(f => ({...f, username: detail.value}))}/></FormField>
        <FormField label={t('Administrator password', '管理者パスワード')} constraintText={t('Validated and never stored.', '検証のみで保存されません。')}><Input type="password" value={form.password} disabled={busy} onChange={({detail}) => setForm(f => ({...f, password: detail.value}))}/></FormField>
        <Button variant="primary" disabled={busy || !form.name.trim() || !form.username || !form.password} onClick={() => {
          const invitation = selected.InvitationId, network = selected.NetworkSummary?.Id;
          run(async signal => {await send(request, region, '/networks/' + network + '/members', 'POST', memberBody({...form, token: token(), invitation}), signal); setForm(blank); await load(page, tokens, signal);}, t('Member created', 'メンバーを作成しました'));
        }}>{t('Create member', 'メンバーを作成')}</Button>
      </SpaceBetween>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
