import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {appRunnerActions, appRunnerCall, appRunnerCreateInput, appRunnerOperationRows, appRunnerPages, appRunnerRows} from './apprunner-services.mjs';

export default function AppRunnerServices({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [picked, setPicked] = useState(null);
  const [operations, setOperations] = useState([]);
  const [form, setForm] = useState({name: '', image: '', port: '', startCommand: '', accessRole: ''});
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {await work(controller.signal);}
    catch (error) {if (active.current === controller) setFeedback({type: 'error', message: error.message});}
    finally {if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}}
  }
  async function load(signal, arn = picked?.arn) {
    const result = await appRunnerPages(request, region, 'ListServices', {}, appRunnerRows, signal);
    setRows(result.rows); setTruncated(result.truncated);
    const current = result.rows.find(row => row.arn === arn) || null;
    setPicked(current);
    setOperations(current ? (await appRunnerPages(request, region, 'ListOperations', {ServiceArn: current.arn}, appRunnerOperationRows, signal)).rows : []);
  }
  // A service in progress settles in the background; read it again until it does.
  useEffect(() => {
    if (!rows.some(row => row.status === 'OPERATION_IN_PROGRESS')) return undefined;
    const timer = setTimeout(() => {if (!active.current) run(load);}, 1500);
    return () => clearTimeout(timer);
  }, [rows]);
  useEffect(() => {run(load);}, []);
  const act = (operation, message) => run(async signal => {
    await appRunnerCall(request, region, operation, {ServiceArn: picked.arn}, signal);
    await load(signal);
    setFeedback({type: 'success', message});
  });
  const create = () => run(async signal => {
    const created = await appRunnerCall(request, region, 'CreateService', appRunnerCreateInput(form), signal);
    setForm({name: '', image: '', port: '', startCommand: '', accessRole: ''});
    await load(signal, created.Service?.ServiceArn);
    setFeedback({type: 'success', message: t('Service created', 'サービスを作成しました')});
  });
  const allowed = picked ? appRunnerActions(picked.status) : appRunnerActions('');
  return <Container header={<Header variant="h2" counter={'(' + rows.length + (truncated ? '+' : '') + ')'}
      description={t('A Python 3.12 server runs in the simulator and answers under /_apprunner/ followed by its service URL. Any other image fails to deploy; the service log says why.',
        'Python 3.12 のサーバーはシミュレーター内で実行され、/_apprunner/ にサービス URL を続けたパスで応答します。ほかのイメージはデプロイに失敗し、理由をサービスログに記録します。')}>{t('App Runner services', 'App Runner サービス')}</Header>}>
    <SpaceBetween size="m">
      <SelectableTable label={t('Select a service', 'サービスを選択')} rowName={item => item.name}
        items={rows} trackBy="arn" selectedItems={picked ? [picked] : []} loading={busy && !rows.length}
        loadingText={t('Loading services', 'サービスを読み込み中')} empty={t('No services', 'サービスはありません')}
        isItemDisabled={item => busy && item.arn !== picked?.arn} onSelectionChange={({detail}) => {const next = detail.selectedItems[0] || null; setPicked(next); run(signal => load(signal, next?.arn));}}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: row => row.name},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 190, cell: row => row.status},
          {id: 'url', header: t('Service URL', 'サービス URL'), minWidth: 260, cell: row => row.url},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: row => row.created}]}/>
      <SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={busy} onClick={() => run(load)}/>
        <Button disabled={busy || !allowed.pause} onClick={() => act('PauseService', t('Pause started', '一時停止を開始しました'))}>{t('Pause', '一時停止')}</Button>
        <Button disabled={busy || !allowed.resume} onClick={() => act('ResumeService', t('Resume started', '再開を開始しました'))}>{t('Resume', '再開')}</Button>
        <Button disabled={busy || !allowed.deploy} onClick={() => act('StartDeployment', t('Deployment started', 'デプロイを開始しました'))}>{t('Start deployment', 'デプロイを開始')}</Button>
        <Button disabled={busy || !allowed.delete} onClick={() => act('DeleteService', t('Deletion started', '削除を開始しました'))}>{t('Delete', '削除')}</Button>
      </SpaceBetween>
      {picked && <Table items={operations} trackBy="id" variant="embedded" header={<Header variant="h3">{t('Operations', 'オペレーション')}</Header>}
        empty={t('No operations', 'オペレーションはありません')}
        columnDefinitions={[
          {id: 'type', header: t('Type', '種類'), minWidth: 170, cell: row => row.type},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: row => row.status},
          {id: 'started', header: t('Started', '開始'), minWidth: 200, cell: row => row.started},
          {id: 'ended', header: t('Ended', '終了'), minWidth: 200, cell: row => row.ended}]}/>}
      <Header variant="h3">{t('Create a service from an image', 'イメージからサービスを作成')}</Header>
      <FormField label={t('Service name', 'サービス名')}><Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
      <FormField label={t('Image identifier', 'イメージ識別子')} constraintText={t('public.ecr.aws/docker/library/python:3.12 runs. Source code repositories are not supported.', '実行できるのは public.ecr.aws/docker/library/python:3.12 です。ソースコードリポジトリは対象外です。')}>
        <Input value={form.image} disabled={busy} onChange={({detail}) => setForm(f => ({...f, image: detail.value}))}/></FormField>
      <FormField label={t('Port', 'ポート')} constraintText={t('Optional; defaults to 8080.', '任意。既定値は 8080 です。')}><Input value={form.port} disabled={busy} onChange={({detail}) => setForm(f => ({...f, port: detail.value}))}/></FormField>
      <FormField label={t('Start command', '開始コマンド')} constraintText={t("A service runs only with python3 -c '<source>' that starts an HTTP server on the port.", "ポートで HTTP サーバーを起動する python3 -c '<ソース>' の場合だけ、サービスが実行されます。")}>
        <Input value={form.startCommand} disabled={busy} onChange={({detail}) => setForm(f => ({...f, startCommand: detail.value}))}/></FormField>
      <FormField label={t('Access role ARN', 'アクセスロール ARN')} constraintText={t('Required for a private ECR image.', 'プライベート ECR イメージでは必須です。')}>
        <Input value={form.accessRole} disabled={busy} onChange={({detail}) => setForm(f => ({...f, accessRole: detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy} onClick={create}>{t('Create service', 'サービスを作成')}</Button>
      {truncated && <Alert type="warning">{t('Only the first pages of services are shown.', 'サービスの先頭のページのみ表示しています。')}</Alert>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
