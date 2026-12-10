import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {nextStatuses, securityIRCase, watcherProblem} from './security-ir-cases.mjs';

export default function SecurityIRCaseActions({request, region, current, busy, write, onCase, t}) {
  const [email, setEmail] = useState('');
  const [confirm, setConfirm] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  const id = current.caseId || current.caseArn?.split('/').pop();
  const closed = current.caseStatus === 'Closed';
  const problem = email ? watcherProblem(email, current.watchers) : '';
  async function act(operation, input, done) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      await securityIRCase(request, region, operation, id, input, controller.signal);
      const latest = await securityIRCase(request, region, 'GetCase', id, null, controller.signal);
      if (!controller.signal.aborted) {onCase(latest); setEmail(''); setConfirm(false); setFeedback({type: 'success', message: done});}
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }
  return <Container header={<Header variant="h2">{t('Case actions', 'ケースの操作')}</Header>}>
    <SpaceBetween size="m">
      {closed ? <Alert type="info">{t('This case is closed and read-only.', 'このケースは終了しており、読み取り専用です。')}</Alert> : <>
        <SpaceBetween direction="horizontal" size="xs">
          {nextStatuses(current.caseStatus).map(status => <Button key={status} disabled={busy}
            onClick={() => act('UpdateCaseStatus', {caseStatus: status}, t('Status updated', '状態を更新しました'))}>
            {t('Move to ', '次へ: ') + status}</Button>)}
        </SpaceBetween>
        <form onSubmit={e => {e.preventDefault(); if (email && !problem) act('UpdateCase', {watchersToAdd: [{email}]}, t('Watcher added', 'ウォッチャーを追加しました'));}}>
          <SpaceBetween size="s">
            <FormField label={t('Watcher email', 'ウォッチャーのメールアドレス')} controlId="security-ir-watcher"
              errorText={problem === 'invalid' ? t('Enter a valid email address.', '有効なメールアドレスを入力してください。') :
                problem === 'duplicate' ? t('This watcher is already on the case.', 'このウォッチャーは追加済みです。') :
                problem === 'full' ? t('A case has at most 30 watchers.', 'ウォッチャーは最大 30 人です。') : undefined}>
              <Input value={email} disabled={busy} onChange={e => setEmail(e.detail.value)}/>
            </FormField>
            <Button formAction="submit" disabled={busy || !email || !!problem}>{t('Add watcher', 'ウォッチャーを追加')}</Button>
          </SpaceBetween>
        </form>
        <SpaceBetween direction="horizontal" size="xs">
          {(current.watchers || []).map(w => <Button key={w.email} disabled={busy}
            ariaLabel={t('Remove watcher ', 'ウォッチャーを削除: ') + w.email}
            onClick={() => act('UpdateCase', {watchersToDelete: [{email: w.email}]}, t('Watcher removed', 'ウォッチャーを削除しました'))}>
            {t('Remove ', '削除: ') + w.email}</Button>)}
        </SpaceBetween>
        {confirm ? <SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={busy} onClick={() => act('CloseCase', null, t('Case closed', 'ケースを終了しました'))}>{t('Confirm close', '終了を確定')}</Button>
          <Button disabled={busy} onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        </SpaceBetween> : <Button disabled={busy} onClick={() => setConfirm(true)}>{t('Close case', 'ケースを終了')}</Button>}
      </>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
