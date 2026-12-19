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
import {useLocale} from './i18n.jsx';
import {ecsCall, ecsLoadCluster, ecsPages, ecsRunInput, ecsServiceInput, latest} from './ecs-workloads.mjs';

export default function ECSWorkloads({region, request, onPending}) {
  const {t} = useLocale();
  const [clusters, setClusters] = useState([]);
  const [cluster, setCluster] = useState('');
  const [view, setView] = useState({tasks: [], services: [], truncated: false});
  const [pickedTask, setPickedTask] = useState(null);
  const [pickedService, setPickedService] = useState(null);
  const [form, setForm] = useState({family: '', subnet: '', count: '1', service: ''});
  const [listError, setListError] = useState(null);
  const [loadError, setLoadError] = useState(null);
  const [writeFeedback, setWriteFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const loads = useRef(latest());
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  const names = arns => arns.map(arn => arn.split('/').pop());
  useEffect(() => {
    const controller = new AbortController();
    ecsPages(request, region, 'ListClusters', {}, 'clusterArns', controller.signal)
      .then(result => {const list = names(result.items); setClusters(list); setListError(null); if (list.length) setCluster(c => c || list[0]);})
      .catch(error => {if (!controller.signal.aborted) setListError(error.message);});
    return () => controller.abort();
  }, []);
  // Each cluster load aborts the previous one and only the newest may apply.
  async function load(name) {
    if (!name) return;
    const ticket = loads.current.begin();
    const controller = new AbortController();
    if (active.current) active.current.abort();
    active.current = controller;
    try {
      const result = await ecsLoadCluster(request, region, name, controller.signal);
      if (!loads.current.current(ticket)) return;
      setView(result); setLoadError(null);
    } catch (error) {
      if (loads.current.current(ticket) && !controller.signal.aborted) setLoadError(error.message);
    } finally {if (active.current === controller) active.current = null;}
  }
  useEffect(() => {setView({tasks: [], services: [], truncated: false}); setPickedTask(null); setPickedService(null); load(cluster);}, [cluster]);
  async function write(work, message) {
    if (busy) return;
    const target = cluster;
    setBusy(true); onPending(true); setWriteFeedback(null);
    try {await work(target); setWriteFeedback({type: 'success', message});}
    catch (error) {setWriteFeedback({type: 'error', message: error.message});}
    finally {setBusy(false); onPending(false); if (target === cluster) load(target);}
  }
  const run = () => write(target => ecsCall(request, region, 'RunTask', ecsRunInput(target, form)), t('Task recorded; it stops with TaskFailedToStart', 'タスクを記録しました（TaskFailedToStart で停止します）'));
  const stop = () => {const task = pickedTask; write(target => ecsCall(request, region, 'StopTask', {cluster: target, task: task.arn}), t('Task stopped', 'タスクを停止しました'));};
  const create = () => write(target => ecsCall(request, region, 'CreateService', ecsServiceInput(target, form)), t('Service created', 'サービスを作成しました'));
  const remove = () => {const service = pickedService; write(target => ecsCall(request, region, 'DeleteService', {cluster: target, service: service.arn}), t('Service deleted', 'サービスを削除しました'));};
  const set = key => ({detail}) => setForm(f => ({...f, [key]: detail.value}));
  return <Container header={<Header variant="h2" description={t('No container runtime exists: each task stays PROVISIONING for 2 seconds and then stops with TaskFailedToStart; services keep a desired count of 0.',
      'コンテナランタイムはありません。各タスクは 2 秒間 PROVISIONING の後 TaskFailedToStart で停止し、サービスの必要数は 0 のままです。')}>{t('ECS tasks and services', 'ECS タスクとサービス')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error">{listError}</Alert>}
      <FormField label={t('Cluster', 'クラスター')}>
        <Select selectedOption={cluster ? {value: cluster, label: cluster} : null} disabled={busy} placeholder={t('No clusters', 'クラスターはありません')}
          options={clusters.map(c => ({value: c, label: c}))} onChange={({detail}) => setCluster(detail.selectedOption.value)}/></FormField>
      <SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={!cluster} onClick={() => load(cluster)}/>
      </SpaceBetween>
      {loadError && <Alert type="error">{loadError}</Alert>}
      <Table items={view.tasks} trackBy="arn" selectionType="single" selectedItems={pickedTask ? [pickedTask] : []}
        header={<Header variant="h3" counter={'(' + view.tasks.length + (view.truncated ? '+' : '') + ')'}>{t('Tasks', 'タスク')}</Header>}
        empty={t('No tasks', 'タスクはありません')} onSelectionChange={({detail}) => setPickedTask(detail.selectedItems[0] || null)}
        ariaLabels={{selectionGroupLabel: t('Select a task', 'タスクを選択'), itemSelectionLabel: (_, item) => item.id, allItemsSelectionLabel: () => t('Select', '選択')}}
        columnDefinitions={[
          {id: 'id', header: t('Task', 'タスク'), minWidth: 280, cell: row => row.id},
          {id: 'definition', header: t('Task definition', 'タスク定義'), minWidth: 160, cell: row => row.definition},
          {id: 'last', header: t('Last status', '最終ステータス'), minWidth: 140, cell: row => row.last},
          {id: 'stop', header: t('Stop code', '停止コード'), minWidth: 170, cell: row => row.stopCode},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 210, cell: row => row.created}]}/>
      <Button disabled={busy || !pickedTask || pickedTask.desired === 'STOPPED'} onClick={stop}>{t('Stop task', 'タスクを停止')}</Button>
      <Table items={view.services} trackBy="arn" selectionType="single" selectedItems={pickedService ? [pickedService] : []}
        header={<Header variant="h3" counter={'(' + view.services.length + ')'}>{t('Services', 'サービス')}</Header>}
        empty={t('No services', 'サービスはありません')} onSelectionChange={({detail}) => setPickedService(detail.selectedItems[0] || null)}
        ariaLabels={{selectionGroupLabel: t('Select a service', 'サービスを選択'), itemSelectionLabel: (_, item) => item.name, allItemsSelectionLabel: () => t('Select', '選択')}}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: row => row.name},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: row => row.status},
          {id: 'definition', header: t('Task definition', 'タスク定義'), minWidth: 160, cell: row => row.definition},
          {id: 'rollout', header: t('Deployment', 'デプロイ'), minWidth: 130, cell: row => row.rollout}]}/>
      <Button disabled={busy || !pickedService} onClick={remove}>{t('Delete service', 'サービスを削除')}</Button>
      <Header variant="h3">{t('Run a task or create a service', 'タスクの実行またはサービスの作成')}</Header>
      <FormField label={t('Task definition', 'タスク定義')} constraintText={t('A Fargate family or family:revision.', 'Fargate のファミリーまたは family:revision。')}>
        <Input value={form.family} disabled={busy} onChange={set('family')}/></FormField>
      <FormField label={t('Subnet IDs', 'サブネット ID')} constraintText={t('Comma separated; stored, not resolved.', 'カンマ区切り。保存のみで解決はしません。')}>
        <Input value={form.subnet} disabled={busy} onChange={set('subnet')}/></FormField>
      <FormField label={t('Count', '数')}><Input value={form.count} type="number" disabled={busy} onChange={set('count')}/></FormField>
      <Button variant="primary" disabled={busy || !cluster} onClick={run}>{t('Run task', 'タスクを実行')}</Button>
      <FormField label={t('Service name', 'サービス名')}><Input value={form.service} disabled={busy} onChange={set('service')}/></FormField>
      <Button disabled={busy || !cluster} onClick={create}>{t('Create service', 'サービスを作成')}</Button>
      {view.truncated && <Alert type="warning">{t('Only the first pages are shown.', '先頭のページのみ表示しています。')}</Alert>}
      {writeFeedback && <Alert type={writeFeedback.type}>{writeFeedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
