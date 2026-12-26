import React, {useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ExpandableSection from '@cloudscape-design/components/expandable-section';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Textarea from '@cloudscape-design/components/textarea';
import {incomplete, off, PagedTable, waiting, WriteMessage} from './panel.jsx';
import {usePages, useWrite, utc} from './panel.mjs';
import {airflow, airflowPages, dagPage, dagPath, indicator, newRunId, pathLimit, runBody, runEnded, runIdRoom, runPage, runProblem, runsPath, schedule, taskEnded, taskPage, tasksPath} from './mwaa-dags.mjs';

// The DAGs of one environment with their runs and tasks.
export default function MwaaDags({request, region, environment, busy, write, t}) {
  const send = (call, signal) => airflow(request, region, environment.name, call, signal);
  const [chosen, setChosen] = useState(''), [runId, setRunId] = useState(''), [form, setForm] = useState({id: '', conf: ''});
  const changes = useWrite(write);
  const dags = usePages('dags', airflowPages(send, '/dags', 'dags', dagPage));
  const failures = usePages('failures', airflowPages(send, '/importErrors', 'import_errors', dagPage));
  const dag = dags.items.find(item => item.dag_id === chosen);
  const runs = usePages(chosen, airflowPages(send, runsPath(chosen), 'dag_runs', runPage, {order_by: '-id'}), items => !items.every(runEnded));
  const reachable = tasksPath(chosen, runId).length <= pathLimit;
  const tasks = usePages(runId && reachable ? chosen + '/' + runId : '', airflowPages(send, tasksPath(chosen, runId), 'task_instances', taskPage), items => !items.every(taskEnded));
  const problem = runProblem(form.id, form.conf);
  const choose = item => { setChosen(item.dag_id); setRunId(''); setForm({id: newRunId(Date.now()), conf: ''}); changes.clear(); };
  const pauseDag = item => changes.run(signal => send({method: 'PATCH', path: dagPath(item.dag_id), body: {is_paused: !item.is_paused}}, signal),
    item.is_paused ? t('The DAG ' + item.dag_id + ' is active.', 'DAG ' + item.dag_id + ' を有効にしました。') : t('The DAG ' + item.dag_id + ' is paused.', 'DAG ' + item.dag_id + ' を一時停止しました。'),
    () => { dags.reload(); if (chosen) runs.reload(); });
  const startRun = () => changes.run(signal => send({method: 'POST', path: runsPath(chosen), body: runBody(form.id, form.conf)}, signal),
    t('The run ' + form.id + ' was added.', '実行 ' + form.id + ' を追加しました。'),
    run => { setRunId(run.dag_run_id); setForm({id: newRunId(Date.now() + 1000), conf: form.conf}); runs.show(0); });
  const state = value => <StatusIndicator type={indicator(value)}>{value ?? 'no_status'}</StatusIndicator>;
  return <Container header={<Header variant="h2" description={t('Read and changed through InvokeRestApi, so your permission for the Airflow role of the environment applies.', 'InvokeRestApi で読み書きします。環境の Airflow ロールへの権限が適用されます。')}>
    {t('DAGs', 'DAG')}</Header>}>
    <SpaceBetween size="l">
      <PagedTable label={t('DAGs of the environment', '環境の DAG')} rowName={item => item.dag_id} rowId={item => item.dag_id} pages={dags} selected={chosen} onSelect={choose}
        description={t('Select a DAG to see and start its runs.', 'DAG を選ぶと、実行の一覧と開始ができます。')}
        empty={t('Airflow has read no DAG yet. It reads the DAG folder of the bucket.', 'Airflow はまだ DAG を読み込んでいません。バケットの DAG フォルダーから読み込みます。')}
        columns={[
          {id: 'dag', header: 'DAG', isRowHeader: true, minWidth: 180, cell: item => <span className="resource-identifier">{item.dag_id}</span>},
          {id: 'state', header: t('State', '状態'), minWidth: 160, cell: item => item.has_import_errors ? <StatusIndicator type="error">{t('Import error', '読み込みエラー')}</StatusIndicator>
            : item.is_paused ? <StatusIndicator type="stopped">{t('Paused', '一時停止')}</StatusIndicator> : <StatusIndicator type="success">{t('Active', '有効')}</StatusIndicator>},
          {id: 'schedule', header: t('Schedule', 'スケジュール'), minWidth: 170, cell: schedule},
          {id: 'next', header: t('Next run', '次の実行'), minWidth: 210, cell: item => utc(item.next_dagrun_create_after)},
          {id: 'action', header: t('Action', '操作'), minWidth: 140, cell: item => <Button {...off(busy && waiting(t))} onClick={() => pauseDag(item)}
            ariaLabel={(item.is_paused ? t('Unpause DAG ', '一時停止を解除: ') : t('Pause DAG ', '一時停止: ')) + item.dag_id}>{item.is_paused ? t('Unpause', '解除') : t('Pause', '一時停止')}</Button>}]}/>
      {failures.items.length > 0 && <Alert type="warning" header={t('Some files of the DAG folder could not be imported', 'DAG フォルダーに、読み込めないファイルがあります')}>
        {failures.items.map(item => <ExpandableSection key={item.import_error_id} headerText={item.filename}><pre style={{whiteSpace: 'pre-wrap', overflowWrap: 'anywhere'}}>{item.stack_trace}</pre></ExpandableSection>)}</Alert>}
      <WriteMessage write={changes}/>
      {chosen && <form onSubmit={event => { event.preventDefault(); if (!busy && !problem) startRun(); }}>
        <SpaceBetween size="s">
          <Header variant="h3" description={dag?.is_paused ? t('This DAG is paused. A new run waits until you unpause it.', 'この DAG は一時停止中です。新しい実行は、解除するまで待ちます。') : undefined}>
            {t('Start a run of ', '実行を開始: ') + chosen}</Header>
          <FormField label={t('Run ID', '実行 ID')} controlId="mwaa-run-id" constraintText={t('The official path of InvokeRestApi has at most ' + pathLimit + ' characters. The tasks of a run of this DAG can be read if the ID has at most ' + runIdRoom(chosen) + '.',
            'InvokeRestApi のパスは最大 ' + pathLimit + ' 文字です。この DAG では、ID が ' + runIdRoom(chosen) + ' 文字以内ならタスクも読めます。')}
            errorText={problem === 'id' ? t('Use 1 to 250 letters, digits and the characters _.~:+-', '英数字と _.~:+- を 1〜250 文字で入力してください。') : problem === 'reserved' ? t('IDs that begin with scheduled__ belong to scheduled runs.', 'scheduled__ で始まる ID はスケジュール実行用です。') : undefined}>
            <Input value={form.id} readOnly={busy} onChange={({detail}) => setForm({...form, id: detail.value})}/></FormField>
          <FormField label={<>{t('Configuration', '設定')}<i>{' - ' + t('optional', '任意')}</i></>} controlId="mwaa-run-conf" description={t('A JSON object that the tasks read as dag_run.conf.', 'タスクが dag_run.conf として読む JSON オブジェクトです。')}
            errorText={problem === 'conf' ? t('Enter a JSON object, for example {"day": 3}.', 'JSON オブジェクトを入力してください（例: {"day": 3}）。') : undefined}>
            <Textarea value={form.conf} readOnly={busy} rows={3} onChange={({detail}) => setForm({...form, conf: detail.value})}/></FormField>
          <Button formAction="submit" variant="primary" {...off(busy ? waiting(t) : problem && incomplete(t))}>{t('Start run', '実行を開始')}</Button>
        </SpaceBetween>
      </form>}
      {chosen && <PagedTable label={t('Runs of ', '実行の一覧: ') + chosen} rowName={item => item.dag_run_id} rowId={item => item.dag_run_id} pages={runs} selected={runId} onSelect={item => setRunId(item.dag_run_id)}
        description={t('The newest run is first. The list follows the runs that have not ended.', '新しい実行が先頭です。終わっていない実行がある間は自動で更新します。')}
        empty={t('This DAG has no run.', 'この DAG の実行はありません。')}
        columns={[
          {id: 'run', header: t('Run ID', '実行 ID'), isRowHeader: true, minWidth: 180, cell: item => <span className="resource-identifier">{item.dag_run_id}</span>},
          {id: 'state', header: t('State', '状態'), minWidth: 120, cell: item => state(item.state)},
          {id: 'type', header: t('Type', '種類'), minWidth: 110, cell: item => item.run_type},
          {id: 'date', header: t('Logical date', '論理日時'), minWidth: 210, cell: item => utc(item.logical_date)},
          {id: 'start', header: t('Started', '開始'), minWidth: 210, cell: item => utc(item.start_date)},
          {id: 'end', header: t('Ended', '終了'), minWidth: 210, cell: item => utc(item.end_date)}]}/>}
      {runId && !reachable && <Alert type="info" header={t('The tasks of this run cannot be read here', 'この実行のタスクはここでは読めません')}>
        {t('InvokeRestApi takes a path of at most ' + pathLimit + ' characters, and the path to the tasks of ' + runId + ' is longer. Start a run with a shorter ID to see its tasks.',
          'InvokeRestApi のパスは最大 ' + pathLimit + ' 文字ですが、' + runId + ' のタスクのパスはそれより長くなります。短い ID で実行を開始すると、タスクを表示できます。')}</Alert>}
      {runId && reachable && <PagedTable label={t('Tasks of ', 'タスクの一覧: ') + runId} rowName={item => item.task_id} rowId={item => item.task_id} pages={tasks}
        empty={t('This run has no task.', 'この実行にタスクはありません。')}
        columns={[
          {id: 'task', header: t('Task', 'タスク'), isRowHeader: true, minWidth: 180, cell: item => <span className="resource-identifier">{item.task_id}</span>},
          {id: 'state', header: t('State', '状態'), minWidth: 180, cell: item => state(item.state)},
          {id: 'operator', header: t('Operator', 'オペレーター'), minWidth: 160, cell: item => item.operator},
          {id: 'try', header: t('Try', '試行'), minWidth: 80, cell: item => item.try_number},
          {id: 'start', header: t('Started', '開始'), minWidth: 210, cell: item => utc(item.start_date)},
          {id: 'end', header: t('Ended', '終了'), minWidth: 210, cell: item => utc(item.end_date)}]}/>}
    </SpaceBetween>
  </Container>;
}
