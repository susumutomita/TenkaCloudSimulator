import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {batch, cancellable, deletable, exitCode, history, jobFromForm} from './gcp-batch.mjs';

const lastPart = name => name.split('/').pop();
const emptyForm = {id: '', script: '#!/usr/bin/env python3\nimport os\nprint("task", os.environ["BATCH_TASK_INDEX"])\n', taskCount: '1', maxRetryCount: '0', maxRunDuration: '30'};

export default function GCPBatchView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const [location, setLocation] = useState(capability.locations[0]);
  const api = useMemo(() => batch(request, capability, location), [request, capability, location]);
  const [page, setPage] = useState('list'), [jobs, setJobs] = useState([]), [detail, setDetail] = useState(null);
  const [form, setForm] = useState(emptyForm), [removing, setRemoving] = useState(false);
  const [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError('');
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) show();
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  const list = () => perform(async signal => {
    const found = await api.list(signal);
    return () => { setJobs(found); setPage('list'); setDetail(null); setRemoving(false); };
  });
  const open = (id, change) => perform(async signal => {
    await change?.(signal);
    const found = await api.get(id, signal);
    return () => { setDetail(found); setPage('detail'); setRemoving(false); };
  });
  const remove = id => perform(async signal => {
    await api.remove(id, signal);
    const found = await api.list(signal);
    return () => { setJobs(found); setPage('list'); setDetail(null); setRemoving(false); };
  });
  useEffect(() => { setJobs([]); setPage('list'); setDetail(null); list(); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(list), [shell, api]);

  const id = detail && lastPart(detail.job.name), status = detail?.job.status;
  const field = (key, label, description, control = Input, extra = {}) => <FormField label={label} description={description} controlId={'gcp-batch-' + key}>
    {React.createElement(control, {value: form[key], disabled: loading, onChange: event => setForm(current => ({...current, [key]: event.detail.value})), ...extra})}</FormField>;
  const refresh = <Button iconName="refresh" disabled={loading} onClick={page === 'detail' ? () => open(id) : list}>{t('Refresh', '更新')}</Button>;
  const back = <Button formAction="none" disabled={loading} onClick={list}>{t('Back to jobs', 'ジョブ一覧に戻る')}</Button>;

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('Jobs run Python scripts in the contained local interpreter. Script output is not stored.', 'ジョブは隔離されたローカルのインタープリターで Python スクリプトを実行します。スクリプトの出力は保存されません。')}>
    {page === 'list' ? t('Jobs', 'ジョブ') : page === 'create' ? t('Create job', 'ジョブを作成') : id}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {page === 'list' && <SpaceBetween size="l">
        <FormField label={t('Location', 'ロケーション')} controlId="gcp-batch-location">
          <Select selectedOption={{value: location, label: location}} options={capability.locations.map(value => ({value, label: value}))}
            disabled={loading} onChange={event => setLocation(event.detail.selectedOption.value)}/>
        </FormField>
        <Table items={jobs} trackBy="name" loading={loading} loadingText={t('Loading jobs', 'ジョブを読み込み中')} columnDefinitions={[
          {id: 'name', header: t('Job name', 'ジョブ名'), minWidth: 180, cell: job => <Button variant="inline-link" onClick={() => open(lastPart(job.name))}>{lastPart(job.name)}</Button>},
          {id: 'state', header: t('State', '状態'), cell: job => job.status.state},
          {id: 'tasks', header: t('Tasks', 'タスク'), cell: job => job.taskGroups[0].taskCount},
          {id: 'created', header: t('Created', '作成日時'), cell: job => job.createTime},
          {id: 'duration', header: t('Run duration', '実行時間'), cell: job => job.status.runDuration || '—'}]}
          header={<Header variant="h2" counter={'(' + jobs.length + ')'} actions={<SpaceBetween direction="horizontal" size="s">{refresh}
            <Button variant="primary" disabled={loading} onClick={() => { setForm(emptyForm); setError(''); setPage('create'); }}>{t('Create job', 'ジョブを作成')}</Button></SpaceBetween>}>{t('Jobs', 'ジョブ')}</Header>}
          empty={<Box textAlign="center">{t('No jobs in this location.', 'このロケーションにジョブはありません。')}</Box>}/>
      </SpaceBetween>}
      {page === 'create' && <form onSubmit={event => { event.preventDefault(); open(form.id, signal => api.create(form.id, jobFromForm(form), signal)); }}>
        <Form actions={<SpaceBetween direction="horizontal" size="s">{back}<Button variant="primary" formAction="submit" loading={loading} disabled={!form.id}>{t('Create', '作成')}</Button></SpaceBetween>}>
          <Container header={<Header variant="h2">{location}</Header>}><SpaceBetween size="m">
            {field('id', t('Job name', 'ジョブ名'), t('Lowercase letters, digits and hyphens.', '英小文字、数字、ハイフンを使用できます。'))}
            {field('script', t('Python script', 'Python スクリプト'), t('The first line must name python3.', '先頭行で python3 を指定します。'), Textarea, {rows: 10, spellcheck: false})}
            {field('taskCount', t('Task count', 'タスク数'), t('1 to 20', '1 から 20'), Input, {type: 'number'})}
            {field('maxRetryCount', t('Retries per task', 'タスクの再試行回数'), t('0 to 10', '0 から 10'), Input, {type: 'number'})}
            {field('maxRunDuration', t('Maximum run duration (seconds)', '最大実行時間（秒）'), t('More than 0 and up to 30', '0 より大きく 30 以下'), Input, {type: 'number', step: 'any'})}
          </SpaceBetween></Container>
        </Form>
      </form>}
      {page === 'detail' && <SpaceBetween size="l">
        <SpaceBetween direction="horizontal" size="s">{back}{refresh}
          <Button disabled={loading || !cancellable(status.state)} onClick={() => open(id, signal => api.cancel(id, signal))}>{t('Cancel job', 'ジョブをキャンセル')}</Button>
          <Button disabled={loading || !deletable(status.state)} onClick={() => setRemoving(true)}>{t('Delete job', 'ジョブを削除')}</Button>
        </SpaceBetween>
        {removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(false)} header={t('Delete this job and its tasks?', 'このジョブとタスクを削除しますか？')}
          action={<Button disabled={loading} onClick={() => remove(id)}>{t('Confirm deletion', '削除を確認')}</Button>}>{t('A running task is stopped.', '実行中のタスクは停止します。')}</Alert>}
        <Container><KeyValuePairs columns={3} items={[
          {label: t('State', '状態'), value: status.state}, {label: t('Created', '作成日時'), value: detail.job.createTime},
          {label: t('Run duration', '実行時間'), value: status.runDuration || '—'}]}/></Container>
        <Table items={detail.tasks} trackBy="name" header={<Header variant="h2">{t('Tasks', 'タスク')}</Header>} columnDefinitions={[
          {id: 'task', header: t('Task', 'タスク'), cell: task => lastPart(task.name)},
          {id: 'state', header: t('State', '状態'), cell: task => task.status.state},
          {id: 'exit', header: t('Exit code of the last failure', '最後の失敗の終了コード'), cell: task => exitCode(task) ?? '—'}]}/>
        <Table items={history(detail.job, detail.tasks)} wrapLines header={<Header variant="h2">{t('Events', 'イベント')}</Header>} columnDefinitions={[
          {id: 'time', header: t('Time', '時刻'), minWidth: 230, cell: event => event.eventTime},
          {id: 'subject', header: t('Subject', '対象'), cell: event => event.subject ? t('Task', 'タスク') + ' ' + event.subject : t('Job', 'ジョブ')},
          {id: 'description', header: t('Description', '説明'), cell: event => event.description}]}
          empty={<Box textAlign="center">{t('No events yet.', 'イベントはまだありません。')}</Box>}/>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
