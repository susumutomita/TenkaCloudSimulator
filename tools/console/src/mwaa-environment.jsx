import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {capacityProblem, mwaaStrategies, mwaaWorkerQuota, updateEnvironment, updateInput} from './mwaa-environment.mjs';

// Worker capacity and replacement strategy of one environment. The change is
// stored; one worker of the simulator runs the DAGs whatever the capacity is.
export default function MwaaCapacity({request, region, environment, current, busy, write, onEnvironment, t}) {
  const [minimum, setMinimum] = useState('');
  const [maximum, setMaximum] = useState('');
  const [strategy, setStrategy] = useState('');
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  const problem = capacityProblem(minimum, maximum, current);
  const messages = {
    integer: t('Enter a whole number of at least 1.', '1 以上の整数を入力してください。'),
    quota: t('The simulator allows at most ' + mwaaWorkerQuota + ' workers (the default service quota).', 'シミュレーターが許可するワーカーは最大 ' + mwaaWorkerQuota + ' です（既定のサービスクォータ）。'),
    range: t('MinWorkers must not exceed MaxWorkers.', 'MinWorkers は MaxWorkers 以下にしてください。'),
  };
  async function save() {
    if (pending.current || problem) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      const latest = await updateEnvironment(request, region, environment.name, updateInput(environment.name, minimum, maximum, strategy), controller.signal);
      if (!controller.signal.aborted) {onEnvironment(latest); setMinimum(''); setMaximum(''); setStrategy(''); setFeedback({type: 'success', message: t('Capacity saved', 'キャパシティを保存しました')});}
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }
  return <Container header={<Header variant="h2" description={t('Stored only: the simulator runs one task at a time. Status: ', '保存のみです。シミュレーターはタスクを一度に 1 つ動かします。ステータス: ') + (current?.Status || 'CREATING')}>
    {t('Worker capacity', 'ワーカーのキャパシティ')}</Header>}>
    <form onSubmit={e => {e.preventDefault(); save();}}>
      <SpaceBetween size="m">
        <div>{t('Current: ', '現在: ')}MinWorkers {current?.MinWorkers ?? '-'}, MaxWorkers {current?.MaxWorkers ?? '-'}</div>
        <FormField label="MinWorkers" controlId="mwaa-min-workers" errorText={problem && problem !== 'empty' ? messages[problem] : undefined}>
          <Input inputMode="numeric" value={minimum} disabled={busy} onChange={e => setMinimum(e.detail.value)}/>
        </FormField>
        <FormField label="MaxWorkers" controlId="mwaa-max-workers">
          <Input inputMode="numeric" value={maximum} disabled={busy} onChange={e => setMaximum(e.detail.value)}/>
        </FormField>
        <FormField label={t('Worker replacement strategy', 'ワーカー置換戦略')} constraintText={t('Optional', '任意')}>
          <Select selectedOption={strategy ? {value: strategy, label: strategy} : null} disabled={busy} placeholder={t('Choose a strategy', '戦略を選択')}
            onChange={e => setStrategy(e.detail.selectedOption.value)} options={mwaaStrategies.map(value => ({value, label: value}))}/>
        </FormField>
        <Button formAction="submit" variant="primary" disabled={busy || !!problem}>{t('Save capacity', 'キャパシティを保存')}</Button>
        {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      </SpaceBetween>
    </form>
  </Container>;
}
