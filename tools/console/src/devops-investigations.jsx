import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {investigationClient, validAlarm, validId} from './devops-investigations.mjs';

const operator = {GreaterThanThreshold:'>', GreaterThanOrEqualToThreshold:'≥',
  LessThanThreshold:'<', LessThanOrEqualToThreshold:'≤'};

function Results({result, t}) {
  const {task, evidence, finding} = result;
  if (!evidence) return <Alert type="info">{task.status === 'CANCELED'
    ? t('This task was canceled.', 'このタスクはキャンセルされました。')
    : t('This task has no execution yet.', 'このタスクはまだ実行されていません。')}</Alert>;

  const label = t('Investigation results','調査結果');
  const empty = finding.state === 'INSUFFICIENT_DATA';
  const item = (label, value) => ({label, value:<span style={{overflowWrap:'anywhere'}}>{value}</span>});
  return <section aria-label={label}>
    <SpaceBetween size="m">
      <Header variant="h3" description={empty
        ? t('No samples matched this minute. The threshold could not be evaluated.',
          'この 1 分間に該当するサンプルがなく、しきい値を判定できませんでした。')
        : t('Saved at investigation time. Later alarm changes do not update these results.',
          '調査時に保存した結果です。以降のアラームの変更は反映されません。')}>{label}</Header>
      <KeyValuePairs columns={3} minColumnWidth={200} items={[
        {label:t('Finding','判定'), value:<StatusIndicator type={empty ? 'info' : finding.state === 'ALARM' ? 'warning' : 'success'}>
          {finding.state}
        </StatusIndicator>},
        item(t('Observed value','実測値'), empty ? t('No data','データなし') : <Box variant="strong">{evidence.value}</Box>),
        item(t('Alarm threshold','アラームのしきい値'), <>{operator[finding.comparisonOperator]} <span>{finding.threshold}</span></>),
        item(t('Statistic','統計'), evidence.statistic),
        item(t('Unit','単位'), evidence.unit),
        item(t('Samples','サンプル数'), evidence.sampleCount),
        item(t('Namespace','名前空間'), evidence.namespace),
        item(t('Metric','メトリクス'), evidence.metricName),
        item(t('Alarm ARN','アラーム ARN'), evidence.alarmArn),
      ]}/>
      <KeyValuePairs columns={2} minColumnWidth={270} items={[
        item(t('Start (UTC)','開始 (UTC)'), evidence.start),
        item(t('End (UTC, exclusive)','終了 (UTC、終了時刻を除く)'), evidence.end),
        item(t('Task ID','タスク ID'), task.taskId),
        item(t('Execution ID','実行 ID'), task.executionId),
      ]}/>
    </SpaceBetween>
  </section>;
}

function problem(t, error, created) {
  if (error.status === 403) return t(
    'Check the permissions for the agent space and cloudwatch:DescribeAlarms on the alarm.',
    'エージェントスペースの権限と、アラームに対する cloudwatch:DescribeAlarms 権限を確認してください。');
  if (error.status === 404) return t('Check the Region, agent space and requested alarm or task.',
    'リージョン、エージェントスペース、指定したアラームまたはタスクを確認してください。');
  if (error.status === 400) return t('Check the investigation details and try again.',
    '調査の入力内容を確認して、もう一度お試しください。');
  if (created) return t('Could not verify the results. Use the task ID to view the investigation again.',
    '結果を確認できませんでした。タスク ID で調査を再表示してください。');
  return t('Could not confirm the request. Retry with the same inputs.',
    'リクエストの結果を確認できませんでした。同じ入力内容でもう一度お試しください。');
}

export function DevOpsInvestigations({request, region, t, onPending}) {
  const client = useMemo(() => investigationClient(request, region), [request, region]);
  const [space, setSpace] = useState('');
  const [alarm, setAlarm] = useState('');
  const [taskId, setTaskId] = useState('');
  const [view, setView] = useState(null);
  const current = view?.client === client ? view : null;
  const busy = !!current?.loading;
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), [client]);

  async function run(create) {
    if (active.current) return;
    const controller = new AbortController();
    const {signal} = controller;
    active.current = controller;
    setView({client, loading:create ? 'create' : 'read'});
    if (create) {
      setTaskId('');
      onPending?.(true);
    }
    let created;
    try {
      const task = await client.task(signal, space, create ? {alarm} : {taskId});
      signal.throwIfAborted();
      if (create) {
        created = task.taskId;
        setTaskId(created);
      }
      const result = await client.results(signal, task);
      if (!signal.aborted) setView({client, result});
    } catch (error) {
      if (!signal.aborted) setView({client, error, created});
    } finally {
      active.current = null;
      if (create) onPending?.(false);
    }
  }

  const label = t('Alarm investigations','アラーム調査');
  const idError = t('Enter the UUID shown in the simulator.', 'シミュレーターに表示された UUID を入力してください。');
  const field = (label, value, change, errorText) => <FormField label={label} errorText={errorText || undefined}>
    <Input ariaLabel={label} value={value} disabled={busy} onChange={({detail}) => {
      change(detail.value);
      setView(null);
    }}/>
  </FormField>;

  return <section aria-label={label}>
    <Container header={<Header variant="h2" description={t(
      'Investigate a local CloudWatch alarm for the last completed minute in this Region, or open a saved task. No alarm actions are triggered.',
      'このリージョンの CloudWatch アラームについて、直近の完了した 1 分間を調査するか、保存したタスクを開きます。アラームアクションは実行しません。')}>
      {label}
    </Header>}>
      <SpaceBetween size="m">
        {field(t('Agent space ID','エージェントスペース ID'), space, value => {
          setSpace(value);
          setTaskId('');
        }, space && !validId(space) && idError)}
        <ColumnLayout columns={2}>
          <SpaceBetween size="s">
            {field(t('Alarm name','アラーム名'), alarm, setAlarm, alarm && !validAlarm(alarm)
              && t('Use 1–255 printable ASCII characters.', '印字可能な半角英数字・記号を 1～255 文字で指定してください。'))}
            <Button variant="primary" loading={current?.loading === 'create'} disabled={busy || !validId(space) || !validAlarm(alarm)}
              onClick={() => run(true)}>{t('Investigate alarm','アラームを調査')}</Button>
          </SpaceBetween>
          <SpaceBetween size="s">
            {field(t('Task ID','タスク ID'), taskId, setTaskId, taskId && !validId(taskId) && idError)}
            <Button loading={current?.loading === 'read'} disabled={busy || !validId(space) || !validId(taskId)}
              onClick={() => run(false)}>{t('View investigation','調査を表示')}</Button>
          </SpaceBetween>
        </ColumnLayout>
        <div aria-live="polite">
          {current?.error && <Alert type="error" header={current.created
            ? t('Task created. Results unavailable.','タスクを作成しましたが結果を表示できません。') : undefined}>
            {problem(t, current.error, current.created)}
          </Alert>}
          {current?.result && <Results result={current.result} t={t}/>}
        </div>
      </SpaceBetween>
    </Container>
  </section>;
}
