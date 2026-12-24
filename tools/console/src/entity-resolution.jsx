import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {formatTime, groupRows, jobKey, jobPath, jobsPath, listAll, matchRequest, metricRows, parseAttributes, readBody, selectionLoader, validMatch} from './entity-resolution.mjs';

const headers = region => ({'X-Simulator-Service': 'entityresolution', 'X-Simulator-Region': region});

const idle = {key: '', loading: false, data: null, error: ''};

// Each list and detail keeps its own request and its own error.
function useSelection(load) {
  const [state, setState] = useState(idle);
  const live = useRef(true);
  const loader = useRef(load);
  loader.current = load;
  const select = useMemo(() => selectionLoader((key, signal) => loader.current(key, signal), next => {if (live.current) setState(next);}), []);
  useEffect(() => () => {live.current = false; select('');}, [select]);
  return [state, select];
}

export default function EntityResolution({region, request}) {
  const {t} = useLocale();
  const [workflows, setWorkflows] = useState([]);
  const [workflow, setWorkflow] = useState('');
  const [sources, setSources] = useState([]);
  const [source, setSource] = useState('');
  const [uniqueId, setUniqueId] = useState('');
  const [text, setText] = useState('');
  const [result, setResult] = useState(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  const [job, setJob] = useState('');
  const [starting, setStarting] = useState(false);
  const [startError, setStartError] = useState('');
  const get = async (path, signal) => {
    const response = await request(path, {headers: headers(region), signal});
    const body = await readBody(response);
    if (!response.ok) throw Error(body.message || 'HTTP ' + response.status);
    return body;
  };
  const [detail, loadDetail] = useSelection((name, signal) => get('/matchingworkflows/' + encodeURIComponent(name), signal));
  const [jobs, loadJobs] = useSelection((name, signal) => listAll((path, options) => request(path, {headers: headers(region), signal, ...options}), jobsPath(name) + '?maxResults=25', 'jobs'));
  const [jobDetail, loadJob] = useSelection((key, signal) => get(jobPath(key), signal));
  useEffect(() => {
    const controller = new AbortController();
    listAll((path, options) => request(path, {headers: headers(region), signal: controller.signal, ...options}), '/matchingworkflows?maxResults=25', 'workflowSummaries')
      .then(items => {if (!controller.signal.aborted) setWorkflows(items.map(item => item.workflowName));})
      .catch(err => {if (!controller.signal.aborted) setError(err.message);});
    return () => {controller.abort(); active.current?.abort();};
  }, [region]);
  useEffect(() => {setWorkflow(''); setSource(''); setJob(''); loadDetail(''); loadJobs(''); loadJob('');}, [region]);
  // A workflow's input sources come only from the detail loaded for it.
  useEffect(() => {setSources(detail.data && detail.key === workflow ? (detail.data.inputSourceConfig || []).map(item => item.inputSourceARN) : []);}, [detail, workflow]);
  function choose(name) {
    setWorkflow(name); setSource(''); setResult(null); setError(''); setJob(''); setStartError('');
    loadDetail(name); loadJobs(name); loadJob('');
  }
  function chooseJob(id) {setJob(id); loadJob(jobKey(workflow, id));}
  async function startJob() {
    if (starting || !workflow) return;
    const name = workflow;
    setStarting(true); setStartError('');
    try {
      const response = await request(jobsPath(name), {method: 'POST', headers: headers(region)});
      const body = await readBody(response);
      if (!response.ok) throw Error(body.message || 'HTTP ' + response.status);
      // The list and the new job are loaded for the workflow that started it.
      await loadJobs(name);
      setJob(body.jobId); loadJob(jobKey(name, body.jobId));
    } catch (err) {setStartError(err.message);}
    finally {setStarting(false);}
  }
  const jobItems = jobs.key === workflow ? jobs.data || [] : [];
  const shownJob = jobDetail.key === jobKey(workflow, job) ? jobDetail.data : null;
  const parsed = parseAttributes(text);
  async function match() {
    if (active.current || parsed.error || !validMatch(workflow, source, uniqueId, parsed.attributes)) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setError('');
    const {path, body} = matchRequest(workflow, source, uniqueId, parsed.attributes);
    try {
      const response = await request(path, {method: 'POST', signal: controller.signal, body: JSON.stringify(body),
        headers: {...headers(region), 'Content-Type': 'application/json'}});
      const data = await readBody(response);
      if (!response.ok) throw Error(data.message || 'HTTP ' + response.status);
      if (active.current === controller) setResult(data);
    } catch (err) {
      if (active.current === controller) {setResult(null); setError(err.message);}
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }
  const lineError = parsed.error === 'duplicate' ? t('Field repeated on line ', '行で項目が重複しています: ') + parsed.line
    : parsed.error ? t('Use field=value on line ', 'field=value 形式にしてください: 行 ') + parsed.line : '';
  return <Container header={<Header variant="h2" description={t('Matches one record against the records this workflow already received, by exact comparison of the matching keys. The record is stored in the local database.', 'このワークフローが既に受け取ったレコードと、マッチングキーの完全一致で 1 件のレコードを照合します。レコードはローカルデータベースに保存されます。')}>{t('Match a record', 'レコードを照合')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Matching workflow', 'マッチングワークフロー')}>
        <Select selectedOption={workflow ? {value: workflow, label: workflow} : null} disabled={busy || starting}
          placeholder={t('Choose a workflow', 'ワークフローを選択')} empty={t('No matching workflows', 'マッチングワークフローなし')}
          options={workflows.map(name => ({value: name, label: name}))} onChange={e => choose(e.detail.selectedOption.value)}/>
      </FormField>
      <FormField label={t('Input source', '入力ソース')}>
        <Select selectedOption={source ? {value: source, label: source} : null} disabled={busy || !sources.length}
          placeholder={t('Choose an input source', '入力ソースを選択')} options={sources.map(arn => ({value: arn, label: arn}))}
          onChange={e => setSource(e.detail.selectedOption.value)}/>
      </FormField>
      <FormField label={t('Unique ID', '一意の ID')} constraintText={t('Up to 38 letters, digits, underscores or hyphens', '38 文字までの英数字、アンダースコア、ハイフン')}>
        <Input value={uniqueId} disabled={busy} onChange={e => setUniqueId(e.detail.value)}/>
      </FormField>
      <FormField label={t('Record attributes', 'レコードの属性')} constraintText={t('One field=value per line', '1 行に 1 つ field=value')} errorText={lineError || undefined}>
        <Textarea value={text} disabled={busy} rows={4} onChange={e => setText(e.detail.value)}/>
      </FormField>
      {detail.error && <Alert type="error">{detail.error}</Alert>}
      <Button variant="primary" loading={busy} disabled={!validMatch(workflow, source, uniqueId, parsed.attributes) || Boolean(parsed.error)} onClick={match}>{t('Match record', 'レコードを照合')}</Button>
      {error && <Alert type="error">{error}</Alert>}
      {result && <Table variant="embedded" items={groupRows(result)} trackBy="key"
        empty={<Box textAlign="center">{t('No match group', '一致グループなし')}</Box>}
        columnDefinitions={[
          {id: 'matchId', header: t('Match ID', 'マッチ ID'), cell: r => r.matchId, minWidth: 260},
          {id: 'rule', header: t('Rule', 'ルール'), cell: r => r.rule || t('None (new group)', 'なし (新規グループ)'), minWidth: 160},
          {id: 'recordId', header: t('Record', 'レコード'), cell: r => r.recordId, minWidth: 120},
          {id: 'source', header: t('Input source', '入力ソース'), cell: r => r.source, minWidth: 300},
        ]}/>}
      {workflow && <>
        <Header variant="h3" description={t('A job reads the CSV AWS Glue tables of the input sources from the local S3 store with the workflow role, groups the records and writes one CSV object under the output path. It finishes before the call returns.', 'ジョブは、ワークフローのロールでローカル S3 から入力ソースの CSV の AWS Glue テーブルを読み込み、レコードをグループ化して出力パスの下に CSV オブジェクトを 1 つ書き込みます。呼び出しが戻る前に完了します。')}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button iconName="refresh" disabled={jobs.loading || starting} onClick={() => {setJob(''); loadJob(''); loadJobs(workflow);}}>{t('Refresh', '更新')}</Button>
            <Button loading={starting} disabled={starting || jobs.loading} onClick={startJob}>{t('Start matching job', 'マッチングジョブを開始')}</Button>
          </SpaceBetween>}>{t('Matching jobs', 'マッチングジョブ')}</Header>
        {startError && <Alert type="error">{startError}</Alert>}
        {jobs.error && <Alert type="error">{jobs.error}</Alert>}
        <SelectableTable label={t('Matching jobs', 'マッチングジョブ')} rowName={r => r.jobId}
          variant="embedded" loading={jobs.loading} loadingText={t('Loading', '読み込み中')} items={jobItems} trackBy="jobId"
          selectedItems={jobItems.filter(item => item.jobId === job)} onSelectionChange={e => chooseJob(e.detail.selectedItems[0]?.jobId || '')}
          empty={<Box textAlign="center">{t('No matching jobs', 'マッチングジョブなし')}</Box>}
          columnDefinitions={[
            {id: 'jobId', header: t('Job ID', 'ジョブ ID'), cell: r => r.jobId, minWidth: 280},
            {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 120},
            {id: 'start', header: t('Started', '開始'), cell: r => formatTime(r.startTime), minWidth: 220},
            {id: 'end', header: t('Ended', '終了'), cell: r => formatTime(r.endTime), minWidth: 220},
          ]}/>
        {jobDetail.error && <Alert type="error">{jobDetail.error}</Alert>}
        {shownJob && <SpaceBetween size="s">
          {shownJob.errorDetails?.errorMessage && <Alert type="error" header={t('Job failed', 'ジョブ失敗')}>{shownJob.errorDetails.errorMessage}</Alert>}
          <Table variant="embedded" items={metricRows(shownJob)} trackBy="name"
            header={<Header variant="h3" description={(shownJob.outputSourceConfig || []).map(o => o.outputS3Path).join(', ')}>{t('Job ', 'ジョブ ')}{shownJob.jobId}</Header>}
            columnDefinitions={[{id: 'name', header: t('Metric', 'メトリクス'), cell: r => r.name, minWidth: 200}, {id: 'value', header: t('Value', '値'), cell: r => r.value, minWidth: 100}]}/>
        </SpaceBetween>}
      </>}
    </SpaceBetween>
  </Container>;
}
