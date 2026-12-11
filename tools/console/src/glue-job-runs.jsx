import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Pagination from '@cloudscape-design/components/pagination';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {PAGE_SIZE, canStart, jobNames, parseBody, rememberToken, requestFor, runRows} from './glue-job-runs.mjs';

// Starts a visual S3 CSV job and lists its runs. A run finishes inside the
// request, so a listed run is always SUCCEEDED or FAILED.
export default function GlueJobRuns({region, request, onPending}) {
  const {t} = useLocale();
  const [names, setNames] = useState([]), [job, setJob] = useState(''), [rows, setRows] = useState([]);
  const [pager, setPager] = useState({index: 0, tokens: [undefined]}), [more, setMore] = useState(false);
  const [busy, setBusy] = useState(false), [error, setError] = useState(''), [started, setStarted] = useState('');
  const active = useRef(null);
  async function send(op, input, signal) {
    const {path, options} = requestFor(op, input, region);
    const response = await request(path, {...options, signal});
    return parseBody(response.status, await response.text());
  }
  function guard(work, mutates) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setError(''); onPending(true);
    work(controller.signal).catch(e => {if (!controller.signal.aborted) setError(e.message);})
      .finally(() => {if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}});
  }
  async function loadNames(signal) {
    const pages = []; let token;
    do {
      const page = await send('ListJobs', token ? {NextToken: token} : {}, signal);
      pages.push(page); token = page.NextToken;
    } while (token && !signal.aborted);
    if (!signal.aborted) setNames(jobNames(pages));
  }
  async function loadRuns(name, index, tokens, signal) {
    const page = await send('GetJobRuns', {JobName: name, MaxResults: PAGE_SIZE, ...(tokens[index] ? {NextToken: tokens[index]} : {})}, signal);
    if (signal.aborted) return;
    setRows(runRows(page.JobRuns)); setMore(!!page.NextToken);
    setPager({index, tokens: rememberToken(tokens, index, page.NextToken)});
  }
  useEffect(() => {
    setJob(''); setRows([]); setNames([]); setStarted(''); setPager({index: 0, tokens: [undefined]}); setMore(false);
    guard(loadNames);
    return () => {active.current?.abort(); active.current = null; onPending(false);};
  }, [region]);
  const choose = name => {setJob(name); setStarted(''); setRows([]); setPager({index: 0, tokens: [undefined]}); setMore(false); guard(s => loadRuns(name, 0, [undefined], s));};
  const start = () => guard(async signal => {
    const {JobRunId} = await send('StartJobRun', {JobName: job}, signal);
    if (signal.aborted) return;
    setStarted(JobRunId);
    await loadRuns(job, 0, [undefined], signal);
  });
  const turn = index => guard(s => loadRuns(job, index, pager.tokens, s));
  const columns = [
    {id: 'id', header: t('Run ID', '実行 ID'), minWidth: 260, cell: r => <code style={{overflowWrap: 'anywhere'}}>{r.id}</code>},
    {id: 'state', header: t('State', '状態'), minWidth: 130, cell: r => <StatusIndicator type={r.state === 'SUCCEEDED' ? 'success' : 'error'}>{r.state}</StatusIndicator>},
    {id: 'started', header: t('Started (UTC)', '開始 (UTC)'), minWidth: 200, cell: r => r.started},
    {id: 'seconds', header: t('Execution time (s)', '実行時間 (秒)'), minWidth: 140, cell: r => r.seconds},
    {id: 'error', header: t('Error', 'エラー'), minWidth: 240, cell: r => r.error || '-'},
  ];
  return <Container header={<Header variant="h2" description={t('Runs one S3 CSV, ApplyMapping, S3 CSV visual job inside the request and keeps its history. Script jobs are refused.', 'S3 CSV、ApplyMapping、S3 CSV のビジュアルジョブをリクエスト内で実行し、履歴を保存します。スクリプトジョブは拒否されます。')}
    actions={<Button variant="primary" disabled={!canStart(job, busy)} onClick={start}>{t('Start job run', 'ジョブ実行を開始')}</Button>}>{t('Visual job runs', 'ビジュアルジョブの実行')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {started && <Alert type="success">{t('Started run ', '開始した実行: ')}<code>{started}</code></Alert>}
      <FormField label={t('Job', 'ジョブ')}><Select selectedOption={job ? {value: job, label: job} : null} disabled={busy} placeholder={t('Choose a job', 'ジョブを選択')}
        options={names.map(n => ({value: n, label: n}))} onChange={e => choose(e.detail.selectedOption.value)}/></FormField>
      <Table variant="embedded" items={rows} trackBy="id" columnDefinitions={columns} loading={busy && !rows.length}
        header={<Header variant="h3" counter={job ? '(' + rows.length + (more ? '+' : '') + ')' : undefined}>{t('Runs, newest first', '実行履歴 (新しい順)')}</Header>}
        empty={<Box textAlign="center">{job ? t('No runs yet', '実行はまだありません') : t('Choose a job to list its runs', 'ジョブを選択すると実行履歴を表示します')}</Box>}
        pagination={job ? <Pagination currentPageIndex={pager.index + 1} pagesCount={pager.tokens.length} openEnd={more} disabled={busy}
          ariaLabels={{nextPageLabel: t('Next page', '次のページ'), previousPageLabel: t('Previous page', '前のページ'), pageLabel: n => t('Page ', 'ページ ') + n}}
          onChange={e => turn(e.detail.currentPageIndex - 1)} onNextPageClick={e => {if (!e.detail.requestedPageAvailable) turn(pager.index + 1);}}/> : undefined}/>
    </SpaceBetween>
  </Container>;
}
