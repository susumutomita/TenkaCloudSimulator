import React, {useEffect, useRef, useState} from 'react';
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
import {clampCount, evaluationPath, scheduleRows, stateNote, validPolicyId} from './dlm-schedules.mjs';

export default function DlmSchedules({region, request}) {
  const {t} = useLocale();
  const [policy, setPolicy] = useState('');
  const [count, setCount] = useState('5');
  const [view, setView] = useState(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  async function evaluate() {
    if (active.current || !validPolicyId(policy)) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setError('');
    try {
      const response = await request(evaluationPath(region, policy, count), {signal: controller.signal});
      if (!response.ok) throw Error(t('Could not evaluate the schedules.', 'スケジュールを評価できません。') + ' (' + response.status + ')');
      const data = await response.json();
      if (active.current === controller) setView(data);
    } catch (err) {
      if (active.current === controller) {setView(null); setError(err.message);}
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }
  const note = stateNote(view);
  const notes = {
    disabled: t('The policy is not ENABLED, so no run is due.', 'ポリシーが ENABLED ではないため、実行予定はありません。'),
    empty: t('The policy lists no schedule.', 'ポリシーにスケジュールがありません。'),
    unsupported: view?.unsupported,
  };
  return <Container header={<Header variant="h2" description={t('Schedule slots computed from the saved policy and the simulator clock, not run times: a run starts within an hour after its slot. Only policies for EBS volumes run.', '保存済みポリシーとシミュレーターの時計から計算したスケジュールのスロットです（実行時刻ではありません。実行はスロットから 1 時間以内に開始されます）。実行されるのは EBS ボリュームのポリシーだけです。')}>{t('Schedule evaluation', 'スケジュール評価')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Policy ID', 'ポリシー ID')} constraintText={t('For example policy-0123456789abcdef0', '例: policy-0123456789abcdef0')}>
        <Input value={policy} onChange={e => setPolicy(e.detail.value)} disabled={busy}/>
      </FormField>
      <FormField label={t('Start times per schedule (1-24)', 'スケジュールごとの開始時刻数 (1-24)')}>
        <Input value={count} inputMode="numeric" onChange={e => setCount(e.detail.value)} onBlur={() => setCount(String(clampCount(count)))} disabled={busy}/>
      </FormField>
      <Button variant="primary" loading={busy} disabled={!validPolicyId(policy)} onClick={evaluate}>{t('Evaluate schedules', 'スケジュールを評価')}</Button>
      {error && <Alert type="error">{error}</Alert>}
      {notes[note] && <Alert type="info">{notes[note]}</Alert>}
      {view?.state === 'ENABLED' && view.notExecuted && <Alert type="warning" header={t('This policy does not run', 'このポリシーは実行されません')}>{view.notExecuted}</Alert>}
      {view && <Table variant="embedded" items={scheduleRows(view)} trackBy="key"
        empty={<Box textAlign="center">{t('No schedules', 'スケジュールなし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Schedule', 'スケジュール'), cell: r => r.name || '-', minWidth: 140},
          {id: 'kind', header: t('Type', '種別'), cell: r => r.kind === 'cron' ? 'cron' : t('Interval', '間隔'), minWidth: 100},
          {id: 'window', header: t('Run starts within', '実行開始の猶予'), cell: r => r.window ? t(r.window + ' minutes after the slot', 'スロットから ' + r.window + ' 分以内') : '-', minWidth: 180},
          {id: 'at', header: t('Next start (UTC)', '次回開始 (UTC)'), cell: r => r.end ? t('No further start time before ', 'これ以降の開始時刻なし (検索上限): ') + r.end : r.at || t('None in the search horizon', '検索範囲内になし'), minWidth: 220},
        ]}/>}
      {view && <Table variant="embedded" items={(view.runs || []).map((run, i) => ({...run, key: String(i)}))} trackBy="key" wrapLines
        header={<Header variant="h3">{t('Last runs', '最近の実行')}</Header>}
        ariaLabels={{tableLabel: t('Last runs', '最近の実行')}}
        empty={<Box textAlign="center">{t('The policy has not run yet.', 'ポリシーはまだ実行されていません。')}</Box>}
        columnDefinitions={[
          {id: 'slot', header: t('Slot (UTC)', 'スロット (UTC)'), cell: r => r.slot},
          {id: 'status', header: t('Status', '状態'), cell: r => r.status},
          {id: 'created', header: t('Snapshots created', '作成数'), cell: r => r.snapshotsCreated},
          {id: 'deleted', header: t('Snapshots deleted', '削除数'), cell: r => r.snapshotsDeleted},
          {id: 'detail', header: t('Details', '詳細'), cell: r => r.detail || '-'},
        ]}/>}
    </SpaceBetween>
  </Container>;
}
