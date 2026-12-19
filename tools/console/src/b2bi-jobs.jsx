import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {call, jobRow, lookupBody, startBody} from './b2bi-jobs.mjs';

// StartTransformerJob and GetTransformerJob on the native API. AWS has no
// operation that lists jobs, so the table shows the jobs started or looked up
// since this panel opened; reload the page and it starts empty.
export default function B2BIJobs({region, request}) {
  const {t} = useLocale();
  const [form, setForm] = useState({transformerId: '', inputBucket: '', inputKey: '', outputBucket: '', outputPrefix: ''});
  const [lookup, setLookup] = useState({transformerId: '', jobId: ''});
  const [rows, setRows] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const set = key => ({detail}) => setForm(current => ({...current, [key]: detail.value}));
  async function run(operation, parsed, after) {
    if (active.current) return;
    if (parsed.error) { setFeedback({type: 'error', message: t(parsed.error, parsed.error)}); return; }
    const controller = new AbortController();
    active.current = controller; setBusy(true); setFeedback(null);
    try {
      const result = await call(request, region, operation, parsed.body, controller.signal);
      if (active.current !== controller) return;
      await after(result, controller.signal);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); }
    }
  }
  const show = async (transformerId, jobId, signal) => {
    const job = await call(request, region, 'GetTransformerJob', {transformerId, transformerJobId: jobId}, signal);
    setRows(current => [jobRow(transformerId, jobId, job), ...current.filter(r => r.key !== transformerId + '/' + jobId)]);
    return job;
  };
  const start = () => { const parsed = startBody(form); run('StartTransformerJob', parsed, async (result, signal) => {
    await show(parsed.body.transformerId, result.transformerJobId, signal);
    setFeedback({type: 'success', message: t('Started job ', 'ジョブを開始しました: ') + result.transformerJobId});
  }); };
  const find = () => { const parsed = lookupBody(lookup.transformerId, lookup.jobId); run('GetTransformerJob', parsed, result => {
    setRows(current => [jobRow(parsed.body.transformerId, parsed.body.transformerJobId, result), ...current.filter(r => r.key !== parsed.body.transformerId + '/' + parsed.body.transformerJobId)]);
    setFeedback({type: 'success', message: t('Loaded', '読み込みました')});
  }); };
  return <Container header={<Header variant="h2" description={t('Transforms one X12 850 004010 purchase order into JSON.', 'X12 850 004010 の発注書 1 件を JSON に変換します。')}>{t('Transformer jobs', 'トランスフォーマージョブ')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Transformer ID', 'トランスフォーマー ID')}><Input value={form.transformerId} disabled={busy} onChange={set('transformerId')}/></FormField>
      <FormField label={t('Input bucket', '入力バケット')}><Input value={form.inputBucket} disabled={busy} onChange={set('inputBucket')}/></FormField>
      <FormField label={t('Input key', '入力キー')}><Input value={form.inputKey} disabled={busy} onChange={set('inputKey')}/></FormField>
      <FormField label={t('Output bucket', '出力バケット')}><Input value={form.outputBucket} disabled={busy} onChange={set('outputBucket')}/></FormField>
      <FormField label={t('Output prefix', '出力プレフィックス')} constraintText={t('Empty or ending with /', '空、または / で終わる')}><Input value={form.outputPrefix} disabled={busy} onChange={set('outputPrefix')}/></FormField>
      <Button variant="primary" disabled={busy} onClick={start}>{t('Start transformer job', 'ジョブを開始')}</Button>
      <FormField label={t('Look up a job: transformer ID', 'ジョブを検索: トランスフォーマー ID')}><Input value={lookup.transformerId} disabled={busy} onChange={({detail}) => setLookup(c => ({...c, transformerId: detail.value}))}/></FormField>
      <FormField label={t('Transformer job ID', 'ジョブ ID')}><Input value={lookup.jobId} disabled={busy} onChange={({detail}) => setLookup(c => ({...c, jobId: detail.value}))}/></FormField>
      <Button disabled={busy} onClick={find}>{t('Get transformer job', 'ジョブを取得')}</Button>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      <Table variant="embedded" items={rows} trackBy="key" empty={t('No jobs started or looked up in this view.', 'この画面で開始または検索したジョブはありません。')}
        columnDefinitions={[
          {id: 'job', header: t('Job ID', 'ジョブ ID'), minWidth: 220, cell: r => <code>{r.jobId}</code>},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: r => r.status},
          {id: 'message', header: t('Message', 'メッセージ'), minWidth: 260, cell: r => r.message},
          {id: 'files', header: t('Output files', '出力ファイル'), minWidth: 280, cell: r => r.files.map(f => <div key={f}><code style={{overflowWrap: 'anywhere'}}>{f}</code></div>)}]}/>
    </SpaceBetween>
  </Container>;
}
