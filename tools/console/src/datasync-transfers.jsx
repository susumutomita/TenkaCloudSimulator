import React, {useCallback, useEffect, useRef, useState} from 'react';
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
import {useLocale} from './i18n.jsx';
import {STORAGE_CLASSES, acceptPage, active, call, emptyView, executionRow, listAll, locationBody, openTask, pageRequest, taskBody} from './datasync-transfers.mjs';

// S3 locations, tasks and task executions on the native DataSync API. Every
// list is read from the API (the generic catalog view leaves native lists
// out); executions are paged with the NextToken the API returns.
export default function DataSyncTransfers({region, request, onPending}) {
  const {t} = useLocale();
  const [locations, setLocations] = useState([]);
  const [tasks, setTasks] = useState([]);
  // The open task, its execution rows and page tokens change together.
  const [view, setView] = useState(emptyView);
  const viewRef = useRef(view);
  viewRef.current = view;
  const {task, rows: executions, tokens, page} = view;
  const [selected, setSelected] = useState([]);
  const [location, setLocation] = useState({bucket: '', subdirectory: '', role: '', storageClass: 'STANDARD'});
  const [draft, setDraft] = useState({source: '', destination: '', name: '', excludes: ''});
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const current = useRef(null);
  // The ref keeps work stable whatever function the parent passes, so the
  // initial load runs once.
  const pending = useRef(onPending);
  pending.current = onPending;
  useEffect(() => () => current.current?.abort(), []);

  const work = useCallback(async action => {
    if (current.current) return;
    const controller = new AbortController();
    current.current = controller; setBusy(true); pending.current?.(true); setFeedback(null);
    try {
      await action(controller.signal);
    } catch (error) {
      if (current.current === controller && error.name !== 'AbortError') setFeedback({type: 'error', message: error.message});
    } finally {
      if (current.current === controller) { current.current = null; setBusy(false); pending.current?.(false); }
    }
  }, []);

  const loadLists = useCallback(async signal => {
    setLocations(await listAll(request, region, 'ListLocations', 'Locations', signal));
    setTasks(await listAll(request, region, 'ListTasks', 'Tasks', signal));
  }, [request, region]);

  // Loads one page for the given view; the result is dropped if the open
  // task changed meanwhile.
  const loadPage = useCallback(async (target, index, signal) => {
    const pending = pageRequest(target, index);
    const body = await call(request, region, 'ListTaskExecutions', pending.input, signal);
    const rows = [];
    for (const entry of body.TaskExecutions || []) {
      rows.push(executionRow(entry.TaskExecutionArn, await call(request, region, 'DescribeTaskExecution', {TaskExecutionArn: entry.TaskExecutionArn}, signal)));
    }
    setView(v => acceptPage(v, pending, body.NextToken, rows)); setSelected([]);
  }, [request, region]);
  const open = useCallback((arn, signal) => openTask(viewRef.current, arn,
    next => { viewRef.current = next; setView(next); setSelected([]); }, (next, index) => loadPage(next, index, signal)), [loadPage]);

  useEffect(() => { work(loadLists); }, [work, loadLists]);

  const options = locations.map(l => ({value: l.LocationArn, label: l.LocationUri, description: l.LocationArn}));
  const pick = value => options.find(o => o.value === value) || null;
  const refusal = parsed => { setFeedback({type: 'error', message: t(parsed.error, parsed.error)}); };

  const createLocation = () => {
    const parsed = locationBody(location);
    if (parsed.error) return refusal(parsed);
    work(async signal => {
      const out = await call(request, region, 'CreateLocationS3', parsed.body, signal);
      await loadLists(signal);
      setFeedback({type: 'success', message: t('Created location ', 'ロケーションを作成しました: ') + out.LocationArn});
    });
  };
  const deleteLocation = arn => work(async signal => {
    await call(request, region, 'DeleteLocation', {LocationArn: arn}, signal);
    await loadLists(signal);
  });
  const createTask = () => {
    const parsed = taskBody(draft);
    if (parsed.error) return refusal(parsed);
    work(async signal => {
      const out = await call(request, region, 'CreateTask', parsed.body, signal);
      await loadLists(signal);
      await open(out.TaskArn, signal);
      setFeedback({type: 'success', message: t('Created task ', 'タスクを作成しました: ') + out.TaskArn});
    });
  };
  const openTask = arn => work(signal => open(arn, signal));
  const startExecution = () => work(async signal => {
    const out = await call(request, region, 'StartTaskExecution', {TaskArn: task}, signal);
    await loadPage(viewRef.current, 0, signal);
    await loadLists(signal);
    setFeedback({type: 'success', message: t('Started ', '開始しました: ') + out.TaskExecutionArn});
  });
  const cancelExecution = arn => work(async signal => {
    await call(request, region, 'CancelTaskExecution', {TaskExecutionArn: arn}, signal);
    await loadPage(viewRef.current, viewRef.current.page, signal);
  });
  const deleteTask = () => work(async signal => {
    await call(request, region, 'DeleteTask', {TaskArn: task}, signal);
    await open('', signal);
    await loadLists(signal);
  });

  const field = (state, setter, key) => ({value: state[key], disabled: busy, onChange: ({detail}) => setter(c => ({...c, [key]: detail.value}))});
  return <Container header={<Header variant="h2" actions={<Button disabled={busy} onClick={() => work(loadLists)}>{t('Refresh', '更新')}</Button>}
    description={t('Copies objects between buckets of the local S3 store with each location\'s bucket access role. An execution runs on the first DataSync request at least 3 seconds after it launched.',
      'ローカル S3 のバケット間で、各ロケーションのバケットアクセスロールを使ってオブジェクトをコピーします。実行は起動から 3 秒以上経過した後の最初の DataSync リクエストで行われます。')}>
    {t('DataSync transfers', 'DataSync 転送')}</Header>}>
    <SpaceBetween size="l">
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      <Table variant="embedded" header={<Header variant="h3" counter={'(' + locations.length + ')'}>{t('S3 locations', 'S3 ロケーション')}</Header>}
        items={locations} trackBy="LocationArn" empty={t('No locations', 'ロケーションはありません')}
        columnDefinitions={[
          {id: 'uri', header: 'URI', minWidth: 220, cell: l => <code style={{overflowWrap: 'anywhere'}}>{l.LocationUri}</code>},
          {id: 'arn', header: 'ARN', minWidth: 300, cell: l => <code style={{overflowWrap: 'anywhere'}}>{l.LocationArn}</code>},
          {id: 'delete', header: '', minWidth: 110, cell: l => <Button variant="inline-link" disabled={busy} ariaLabel={t('Delete location ', 'ロケーションを削除 ') + l.LocationUri} onClick={() => deleteLocation(l.LocationArn)}>{t('Delete', '削除')}</Button>}]}/>
      <SpaceBetween size="s">
        <FormField label={t('Bucket', 'バケット')}><Input {...field(location, setLocation, 'bucket')}/></FormField>
        <FormField label={t('Subdirectory (prefix)', 'サブディレクトリ (プレフィックス)')}><Input {...field(location, setLocation, 'subdirectory')}/></FormField>
        <FormField label={t('Bucket access role ARN', 'バケットアクセスロール ARN')}><Input {...field(location, setLocation, 'role')}/></FormField>
        <FormField label={t('Storage class', 'ストレージクラス')}><Select disabled={busy} selectedOption={{value: location.storageClass, label: location.storageClass}}
          options={STORAGE_CLASSES.map(c => ({value: c, label: c}))} onChange={({detail}) => setLocation(c => ({...c, storageClass: detail.selectedOption.value}))}/></FormField>
        <Button disabled={busy} onClick={createLocation}>{t('Create S3 location', 'S3 ロケーションを作成')}</Button>
      </SpaceBetween>
      <Table variant="embedded" header={<Header variant="h3" counter={'(' + tasks.length + ')'}>{t('Tasks', 'タスク')}</Header>}
        items={tasks} trackBy="TaskArn" empty={t('No tasks', 'タスクはありません')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: k => <Button variant="inline-link" disabled={busy} onClick={() => openTask(k.TaskArn)}>{k.Name || k.TaskArn.split('/').pop()}</Button>},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: k => k.Status},
          {id: 'mode', header: t('Mode', 'モード'), minWidth: 100, cell: k => k.TaskMode}]}/>
      <SpaceBetween size="s">
        <FormField label={t('Source location', '転送元ロケーション')}><Select disabled={busy} selectedOption={pick(draft.source)} options={options} placeholder={t('Choose', '選択')}
          onChange={({detail}) => setDraft(c => ({...c, source: detail.selectedOption.value}))}/></FormField>
        <FormField label={t('Destination location', '転送先ロケーション')}><Select disabled={busy} selectedOption={pick(draft.destination)} options={options} placeholder={t('Choose', '選択')}
          onChange={({detail}) => setDraft(c => ({...c, destination: detail.selectedOption.value}))}/></FormField>
        <FormField label={t('Task name', 'タスク名')}><Input {...field(draft, setDraft, 'name')}/></FormField>
        <FormField label={t('Exclude filter', '除外フィルター')} constraintText={t('SIMPLE_PATTERN, patterns separated by |', 'SIMPLE_PATTERN。パターンを | で区切ります')}><Input {...field(draft, setDraft, 'excludes')}/></FormField>
        <Button disabled={busy} onClick={createTask}>{t('Create task', 'タスクを作成')}</Button>
      </SpaceBetween>
      {task && <SelectableTable label={t('Task executions', 'タスク実行')} rowName={r => r.arn.split('/').pop()}
        variant="embedded" items={executions} trackBy="key" selectedItems={selected}
        onSelectionChange={({detail}) => setSelected(detail.selectedItems)} empty={t('No executions on this page', 'このページに実行はありません')}
        header={<Header variant="h3" description={<code style={{overflowWrap: 'anywhere'}}>{task}</code>} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={busy} onClick={startExecution}>{t('Start execution', '実行を開始')}</Button>
          <Button disabled={busy || !selected[0] || !active(selected[0].status)} onClick={() => cancelExecution(selected[0].arn)}>{t('Cancel execution', '実行をキャンセル')}</Button>
          <Button disabled={busy} onClick={() => work(signal => loadPage(viewRef.current, viewRef.current.page, signal))}>{t('Reload', '再読み込み')}</Button>
          <Button disabled={busy} onClick={deleteTask}>{t('Delete task', 'タスクを削除')}</Button></SpaceBetween>}>{t('Task executions', 'タスク実行')}</Header>}
        footer={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || page === 0} onClick={() => work(signal => loadPage(viewRef.current, viewRef.current.page - 1, signal))}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={busy || !tokens[page + 1]} onClick={() => work(signal => loadPage(viewRef.current, viewRef.current.page + 1, signal))}>{t('Next page', '次のページ')}</Button></SpaceBetween>}
        columnDefinitions={[
          {id: 'id', header: t('Execution', '実行'), minWidth: 190, cell: r => <code>{r.arn.split('/').pop()}</code>},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: r => r.status},
          {id: 'files', header: t('Transferred / verified / skipped', '転送 / 検証 / スキップ'), minWidth: 200, cell: r => r.transferred + ' / ' + r.verified + ' / ' + r.skipped},
          {id: 'bytes', header: t('Bytes written', '書き込みバイト'), minWidth: 120, cell: r => r.bytes},
          {id: 'started', header: t('Started', '開始'), minWidth: 200, cell: r => r.started},
          {id: 'error', header: t('Error', 'エラー'), minWidth: 240, cell: r => r.error}]}/>}
    </SpaceBetween>
  </Container>;
}
