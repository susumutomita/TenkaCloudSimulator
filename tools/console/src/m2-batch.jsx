import React, {useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {Confirm, off, PagedTable, waiting, WriteMessage} from './panel.jsx';
import {usePages, useWrite, utc} from './panel.mjs';
import {batchAPI, parameters, unfinished} from './m2-batch.mjs';

export default function M2Batch({request, region, applicationId, version, busy, write}) {
  const {t} = useLocale();
  const api = batchAPI(request, region, applicationId);
  const changes = useWrite(write);
  const application = usePages(applicationId, api.application);
  const app = application.items[0], running = app?.status === 'Running';
  const environments = usePages(applicationId, api.environments);
  const deployments = usePages(applicationId, api.deployments);
  const executions = usePages(applicationId, api.executions, jobs => jobs.some(unfinished));
  const files = usePages(running ? String(app.deployedVersion?.applicationVersion ?? applicationId) : '', api.files);
  const [target, setTarget] = useState(''), [file, setFile] = useState(''), [text, setText] = useState('');
  const [cancel, setCancel] = useState('');
  const envs = environments.items.filter(env => env.engineType === 'microfocus')
    .map(env => ({label: env.name, value: env.environmentId, description: env.environmentId}));
  const selected = envs.find(env => env.value === (app?.environmentId || target));
  const names = files.items.map(item => ({label: item.fileBatchJobDefinition.fileName, value: item.fileBatchJobDefinition.fileName}));
  const chosen = names.find(item => item.value === file);
  const params = parameters(text);
  const wait = busy && waiting(t);
  const unavailable = wait || (application.loading || application.error) && t('Refresh the application status first.', 'アプリケーションの状態を更新してください。');
  const checked = action => async signal => {
    if (!await api.current(app, signal)) {
      throw Error(t('The application changed. Refresh status before trying again.', 'アプリケーションが変更されました。状態を更新してから再試行してください。'));
    }
    return action(signal);
  };
  const refresh = () => {
    application.reload();
    environments.reload();
    deployments.show(0);
    executions.show(0);
    if (running) files.reload();
  };
  const status = {id: 'status', header: t('Status', '状態'), cell: row => row.status, minWidth: 130};
  return <SpaceBetween size="m">
    <Header variant="h3" actions={<Button disabled={busy} onClick={refresh}>{t('Refresh status', '状態を更新')}</Button>}>
      {t('Deployment and batch jobs', 'デプロイとバッチジョブ')}</Header>
    {application.error && <Alert type="error">{application.error.message}</Alert>}
    {app && <KeyValuePairs columns={3} items={[
      {label: t('Application status', 'アプリケーションの状態'), value: app.status},
      {label: t('Deployed version', 'デプロイ済みバージョン'), value: app.deployedVersion?.applicationVersion ?? '—'},
      {label: t('Environment ID', '環境 ID'), value: app.environmentId || '—'},
    ]}/>}
    {app && !running && <SpaceBetween size="s">
      <FormField label={t('Micro Focus environment', 'Micro Focus 環境')} errorText={environments.error?.message}
        description={t('Select a version above. Stop the application before deploying a different version.', '上の一覧でバージョンを選択します。別のバージョンをデプロイする前にアプリケーションを停止してください。')}>
        <Select selectedOption={selected || null} options={envs} disabled={busy || !!app.environmentId}
          placeholder={t('Choose an environment', '環境を選択')} statusType={environments.loading ? 'loading' : 'finished'}
          empty={t('No Micro Focus environments', 'Micro Focus 環境はありません')} onChange={({detail}) => setTarget(detail.selectedOption.value)}/>
      </FormField>
      <Button {...off(unavailable || (!version || !selected || environments.error) && t('Choose a version and environment.', 'バージョンと環境を選択してください。'))}
        onClick={() => changes.run(checked(signal => api.deploy(version, selected.value, signal)), t('Version ' + version + ' deployed.', 'バージョン ' + version + ' をデプロイしました。'), refresh)}>
        {version ? t('Deploy version ', 'デプロイするバージョン: ') + version : t('Deploy version', 'バージョンをデプロイ')}</Button>
    </SpaceBetween>}
    {app?.environmentId && <Button {...off(unavailable)} onClick={() => changes.run(checked(running ? api.stop : api.start),
      running ? t('Application stopped.', 'アプリケーションを停止しました。') : t('Application started.', 'アプリケーションを開始しました。'), refresh)}>
      {running ? t('Stop application', 'アプリケーションを停止') : t('Start application', 'アプリケーションを開始')}</Button>}
    <WriteMessage write={changes}/>
    <PagedTable label={t('Deployments', 'デプロイ履歴')} pages={deployments} rowId={row => row.deploymentId} rowName={row => row.deploymentId}
      empty={t('No deployments', 'デプロイ履歴はありません')} columns={[
        {id: 'id', header: t('Deployment ID', 'デプロイ ID'), cell: row => row.deploymentId, isRowHeader: true},
        {id: 'version', header: t('Version', 'バージョン'), cell: row => row.applicationVersion},
        {id: 'environment', header: t('Environment ID', '環境 ID'), cell: row => row.environmentId},
        status, {id: 'created', header: t('Created', '作成日時'), cell: row => utc(row.creationTime)},
      ]}/>
    {running && <SpaceBetween size="s">
      <FormField label={t('JCL file', 'JCL ファイル')} errorText={files.error?.message}>
        <Select options={names} selectedOption={chosen || null} disabled={busy} placeholder={t('Choose a job', 'ジョブを選択')}
          statusType={files.loading ? 'loading' : 'finished'} empty={t('No job definitions', 'ジョブ定義はありません')}
          onChange={({detail}) => setFile(detail.selectedOption.value)}/>
      </FormField>
      <FormField label={t('Job parameters (optional)', 'ジョブパラメーター（任意）')}
        description={t('Enter JCL symbols as a JSON object, for example {"OUT":"DEMO.OUT"}.', 'JCL シンボルを JSON オブジェクトで入力します。例: {"OUT":"DEMO.OUT"}')}
        errorText={!params ? t('Use a JSON object with string values.', '値が文字列の JSON オブジェクトを入力してください。') : undefined}>
        <Textarea rows={2} readOnly={busy} value={text} onChange={({detail}) => setText(detail.value)}/>
      </FormField>
      <Button variant="primary" {...off(unavailable || (!chosen || !params || files.error || files.loading) && t('Choose a file and check the parameters.', 'ファイルを選択してパラメーターを確認してください。'))}
        onClick={() => changes.run(checked(signal => api.run(file, params, signal)), t('Job submitted: ', 'ジョブを送信しました: ') + file, () => executions.show(0))}>
        {t('Start batch job', 'バッチジョブを開始')}</Button>
    </SpaceBetween>}
    <PagedTable label={t('Batch job executions', 'バッチジョブ実行履歴')} pages={executions} rowId={job => job.executionId} rowName={job => job.executionId}
      empty={t('No executions', '実行履歴はありません')} columns={[
        {id: 'job', header: t('Job', 'ジョブ'), cell: job => job.jobName, isRowHeader: true},
        {id: 'id', header: t('Execution ID', '実行 ID'), cell: job => job.executionId},
        status, {id: 'code', header: t('Return code', '戻り値'), cell: job => job.returnCode ?? '—'},
        {id: 'start', header: t('Started', '開始日時'), cell: job => utc(job.startTime)},
        {id: 'cancel', header: t('Action', '操作'), cell: job => unfinished(job) && <Button {...off(wait)} ariaLabel={t('Cancel execution ', '実行をキャンセル: ') + job.executionId}
          onClick={() => setCancel(job.executionId)}>{t('Cancel job', 'ジョブをキャンセル')}</Button>},
      ]}/>
    <Confirm visible={!!cancel} title={t('Cancel batch job?', 'バッチジョブをキャンセルしますか？')} action={t('Cancel job', 'ジョブをキャンセル')}
      onCancel={() => setCancel('')} onConfirm={() => {
        setCancel('');
        changes.run(signal => api.cancel(cancel, signal), t('Job cancelled: ', 'ジョブをキャンセルしました: ') + cancel, executions.reload);
      }}>{t('This stops execution ', '次の実行を停止します: ') + cancel}</Confirm>
  </SpaceBetween>;
}
