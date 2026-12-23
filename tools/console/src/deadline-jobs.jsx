import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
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
import {allSteps, counted, currentToken, deadlineCall, firstPager, jobActions, jobRow, listPage, nextPager, previousPager, submitInput, taskRow} from './deadline-jobs.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// The tasks of one step, with paging. Mounted with key={step id}: a load for
// another step is aborted and never shown here.
function StepTasks({t, region, request, ids, revision}) {
  const [pager, setPager] = useState(firstPager());
  const [items, setItems] = useState([]), [next, setNext] = useState(undefined);
  const [error, setError] = useState(''), [loading, setLoading] = useState(true);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    deadlineCall(request, region, 'ListTasks', ids, {nextToken: currentToken(pager)}, controller.signal).then(body => {
      if (controller.signal.aborted) return;
      const page = listPage(body, 'tasks');
      setItems(page.items.map(taskRow)); setNext(page.next);
    }).catch(cause => { if (!controller.signal.aborted) { setItems([]); setError(cause.message); } })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, ids.job, ids.step, pager, revision]);
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    <Table loading={loading} loadingText={t('Loading', '読み込み中')} items={items} trackBy="id" empty={t('No tasks', 'タスクはありません')}
      header={<Header variant="h3" description={<code>ListTasks</code>} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={pager.index === 0 || loading} onClick={() => setPager(previousPager(pager))}>{t('Previous', '前へ')}</Button>
        <Button disabled={!next || loading} onClick={() => setPager(nextPager(pager, next))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Tasks', 'タスク')}</Header>}
      columnDefinitions={[{id: 'id', header: t('Task ID', 'タスク ID'), minWidth: 240, cell: item => exact(item.id)},
        {id: 'parameters', header: t('Parameters', 'パラメーター'), minWidth: 160, cell: item => item.parameters},
        {id: 'status', header: t('Run status', '実行状態'), minWidth: 120, cell: item => item.status}]}/>
  </SpaceBetween>;
}

// One job: its summary, the UpdateJob actions and its steps. Mounted with
// key={job id}, so a new selection is a new instance: an earlier load is
// aborted, and an action always names this instance's job.
function JobDetail({t, region, request, ids, onChanged, onPending}) {
  const [job, setJob] = useState(null), [steps, setSteps] = useState([]), [truncated, setTruncated] = useState(false);
  const [step, setStep] = useState(null);
  const [loadError, setLoadError] = useState(''), [stepsError, setStepsError] = useState(''), [actionError, setActionError] = useState(''), [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoadError(''); setStepsError('');
    deadlineCall(request, region, 'GetJob', ids, undefined, controller.signal)
      .then(body => { if (!controller.signal.aborted) setJob(jobRow(body)); })
      .catch(cause => { if (!controller.signal.aborted) { setJob(null); setLoadError(cause.message); } });
    allSteps(request, region, ids, controller.signal)
      .then(result => { if (!controller.signal.aborted) { setSteps(result.steps); setTruncated(result.truncated); } })
      .catch(cause => { if (!controller.signal.aborted) { setSteps([]); setStepsError(cause.message); } });
    return () => controller.abort();
  }, [request, region, ids.job, revision]);
  async function act(action) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setActionError(''); setNotice('');
    try {
      await deadlineCall(request, region, 'UpdateJob', ids, action.input, controller.signal);
      if (controller.signal.aborted) return;
      setNotice(t('Job updated: ', 'ジョブを更新しました: ') + action.key); setRevision(value => value + 1); onChanged();
    } catch (cause) { if (!controller.signal.aborted) setActionError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  const labels = {READY: t('Requeue', '再キュー'), SUSPENDED: t('Suspend', '一時停止'), CANCELED: t('Cancel', 'キャンセル'),
    SUCCEEDED: t('Mark succeeded', '成功にする'), FAILED: t('Mark failed', '失敗にする'), ARCHIVED: t('Archive', 'アーカイブ')};
  return <SpaceBetween size="m">
    <Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
      {jobActions.map(action => <Button key={action.key} disabled={busy || !job || job.lifecycle !== 'CREATE_COMPLETE'} onClick={() => act(action)}>{labels[action.key]}</Button>)}
    </SpaceBetween>}>{exact(ids.job)}</Header>
    {loadError && <Alert type="error">{loadError}</Alert>}
    {actionError && <Alert type="error">{actionError}</Alert>}
    {notice && <Alert type="success">{notice}</Alert>}
    {job && <SpaceBetween size="xxs">
      <div>{t('Name', '名前')}: {job.name}</div>
      <div>{t('Lifecycle', 'ライフサイクル')}: {job.lifecycle}</div>
      <div>{t('Run status', '実行状態')}: {job.status || '-'}</div>
      <div>{t('Tasks', 'タスク')}: {counted(job.counts) || '-'}</div>
    </SpaceBetween>}
    {stepsError && <Alert type="error">{stepsError}</Alert>}
    {truncated && <Alert type="info">{t('Only the first 20 pages of steps are shown.', 'ステップは最初の 20 ページだけを表示しています。')}</Alert>}
    <SelectableTable label={t('Steps', 'ステップ')} rowName={item => item.name} items={steps} trackBy="id" empty={t('No steps', 'ステップはありません')}
      selectedItems={steps.filter(item => item.id === step)} onSelectionChange={({detail}) => setStep(detail.selectedItems[0]?.id ?? null)}
      header={<Header variant="h3" counter={'(' + steps.length + ')'} description={<code>ListSteps</code>}>{t('Steps', 'ステップ')}</Header>}
      columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.name},
        {id: 'status', header: t('Run status', '実行状態'), minWidth: 120, cell: item => item.status},
        {id: 'counts', header: t('Tasks', 'タスク'), minWidth: 180, cell: item => counted(item.counts)}]}/>
    {step && <StepTasks key={step} t={t} region={region} request={request} ids={{...ids, step}} revision={revision}/>}
  </SpaceBetween>;
}

// The jobs of one queue, with paging, a submit form and the selected job.
// No worker exists: a task is never run and changes only through UpdateJob,
// UpdateStep and UpdateTask.
export default function DeadlineJobs({region, request, farm, queue, onPending}) {
  const {t} = useLocale();
  const ids = {farm, queue};
  const [pager, setPager] = useState(firstPager());
  const [items, setItems] = useState([]), [next, setNext] = useState(undefined);
  const [selected, setSelected] = useState(null);
  const [error, setError] = useState(''), [submitError, setSubmitError] = useState(''), [notice, setNotice] = useState('');
  const [loading, setLoading] = useState(true), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const [template, setTemplate] = useState(''), [type, setType] = useState('YAML'), [priority, setPriority] = useState('50');
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    deadlineCall(request, region, 'ListJobs', ids, {nextToken: currentToken(pager)}, controller.signal).then(body => {
      if (controller.signal.aborted) return;
      const page = listPage(body, 'jobs');
      setItems(page.items.map(jobRow)); setNext(page.next);
    }).catch(cause => { if (!controller.signal.aborted) { setItems([]); setError(cause.message); } })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, farm, queue, pager, revision]);
  async function submit() {
    if (active.current) return;
    const built = submitInput(template, type, priority);
    if (built.error) {
      setSubmitError({template: t('Paste an Open Job Description job template.', 'Open Job Description のジョブテンプレートを貼り付けてください。'),
        type: t('Choose JSON or YAML.', 'JSON か YAML を選んでください。'),
        priority: t('Priority must be a whole number from 0 to 100.', '優先度は 0 から 100 の整数にしてください。')}[built.error]);
      return;
    }
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setSubmitError(''); setNotice('');
    try {
      const body = await deadlineCall(request, region, 'CreateJob', ids, built.input, controller.signal);
      if (controller.signal.aborted) return;
      setNotice(t('Submitted ', '送信しました: ') + body.jobId); setRevision(value => value + 1);
    } catch (cause) { if (!controller.signal.aborted) setSubmitError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  return <Container header={<Header variant="h2" description={t('Jobs of this queue. No worker runs a task here: a task changes only when you requeue, suspend, cancel or mark it with UpdateJob, UpdateStep or UpdateTask.',
    'このキューのジョブです。ここではワーカーがタスクを実行しません。タスクは UpdateJob、UpdateStep、UpdateTask で再キュー、一時停止、キャンセル、成功・失敗にしたときだけ変わります。')}
    actions={<Button iconName="refresh" ariaLabel={t('Refresh', '更新')} onClick={() => setRevision(value => value + 1)}/>}>{t('Deadline Cloud jobs', 'Deadline Cloud ジョブ')}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error">{error}</Alert>}
      <SelectableTable label={t('Jobs', 'ジョブ')} rowName={item => item.name + ' ' + item.id}
        loading={loading} loadingText={t('Loading', '読み込み中')} items={items} trackBy="id"
        selectedItems={items.filter(item => item.id === selected)} onSelectionChange={({detail}) => setSelected(detail.selectedItems[0]?.id ?? null)}
        empty={t('No jobs', 'ジョブはありません')}
        header={<Header variant="h3" counter={'(' + items.length + (next ? '+' : '') + ')'} description={<code>ListJobs</code>} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={pager.index === 0 || loading} onClick={() => setPager(previousPager(pager))}>{t('Previous', '前へ')}</Button>
          <Button disabled={!next || loading} onClick={() => setPager(nextPager(pager, next))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Jobs', 'ジョブ')}</Header>}
        columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
          {id: 'status', header: t('Run status', '実行状態'), minWidth: 120, cell: item => item.status || item.lifecycle},
          {id: 'lifecycle', header: t('Lifecycle', 'ライフサイクル'), minWidth: 150, cell: item => item.lifecycle},
          {id: 'priority', header: t('Priority', '優先度'), minWidth: 90, cell: item => item.priority},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: item => item.created}]}/>
      {selected && <JobDetail key={selected} t={t} region={region} request={request} ids={{...ids, job: selected}} onPending={onPending}
        onChanged={() => setRevision(value => value + 1)}/>}
      <Header variant="h3">{t('Submit a job', 'ジョブを送信')}</Header>
      {submitError && <Alert type="error">{submitError}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      <FormField label={t('Job template', 'ジョブテンプレート')}><Textarea rows={8} value={template} onChange={({detail}) => setTemplate(detail.value)}/></FormField>
      <FormField label={t('Template type', 'テンプレートの形式')}><Select selectedOption={{value: type, label: type}} options={[{value: 'YAML', label: 'YAML'}, {value: 'JSON', label: 'JSON'}]}
        onChange={({detail}) => setType(detail.selectedOption.value)}/></FormField>
      <FormField label={t('Priority', '優先度')}><Input value={priority} onChange={({detail}) => setPriority(detail.value)}/></FormField>
      <Button variant="primary" disabled={busy} onClick={submit}>{t('Submit job', 'ジョブを送信')}</Button>
    </SpaceBetween>
  </Container>;
}
