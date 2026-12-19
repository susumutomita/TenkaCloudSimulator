import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {SV1, deviceSummary, headers, parseBody, searchAll, taskRows} from './braket-tasks.mjs';

// One section's load: its own result, busy flag and error. A newer load
// aborts the older one, and leaving the panel aborts the last one.
function useLoad(load, region) {
  const [state, setState] = useState({value: null, busy: false, error: ''});
  const active = useRef(null);
  async function run() {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setState(s => ({...s, busy: true, error: ''}));
    try {
      const value = await load(controller.signal);
      if (active.current === controller) setState({value, busy: false, error: ''});
    } catch (e) {
      if (active.current === controller && !controller.signal.aborted) setState({value: null, busy: false, error: e.message});
    }
  }
  useEffect(() => {run(); return () => active.current?.abort();}, [region]);
  return [state, run];
}

// Read-only view of the local SV1 device and the quantum tasks of the
// Region. Tasks are created through the API and finish inside the call.
export default function BraketTasks({region, request}) {
  const {t} = useLocale();
  const send = async (path, options, signal) => {
    const response = await request(path, {...options, headers: headers(region), signal});
    return parseBody(response.status, await response.text());
  };
  const [device, reloadDevice] = useLoad(signal => send('/device/' + encodeURIComponent(SV1), {method: 'GET'}, signal), region);
  const [tasks, reloadTasks] = useLoad(signal => searchAll(input => send('/quantum-tasks', {method: 'POST', body: JSON.stringify(input)}, signal)), region);
  const summary = device.value ? deviceSummary(device.value) : null;
  return <Container header={<Header variant="h2"
    description={t('The local device is the simulator\'s own state-vector backend under the SV1 ARN, not AWS\'s SV1. Results are sampled with a generator seeded by the task and written to local S3.', 'ローカルのデバイスは SV1 の ARN で提供するシミュレーター独自の状態ベクトル計算で、AWS の SV1 ではありません。結果はタスクごとに固定したシードで標本化し、ローカル S3 に書き込みます。')}>
    {t('Devices and quantum tasks', 'デバイスと量子タスク')}</Header>}>
    <SpaceBetween size="m">
      <Header variant="h3" actions={<Button iconName="refresh" ariaLabel={t('Refresh device', 'デバイスを更新')} loading={device.busy} onClick={reloadDevice}/>}>{t('Device', 'デバイス')}</Header>
      {device.error && <Alert type="error" header={t('The device could not be read', 'デバイスを取得できませんでした')}>{device.error}</Alert>}
      {summary && <KeyValuePairs columns={3} items={[
        {label: t('Name', '名前'), value: summary.name + ' (' + summary.provider + ')'},
        {label: t('Status', 'ステータス'), value: summary.status},
        {label: t('Qubits', '量子ビット数'), value: String(summary.qubits)},
        {label: t('Shots', 'ショット数'), value: summary.shots},
        {label: t('Gates', 'ゲート'), value: summary.gates},
        {label: 'ARN', value: SV1},
      ]}/>}
      {tasks.error && <Alert type="error" header={t('Quantum tasks could not be listed', '量子タスクを一覧できませんでした')}>{tasks.error}</Alert>}
      {tasks.value && !tasks.value.complete && <Alert type="warning">{t('The list stopped before its last page.', '最後のページの前で一覧が止まりました。')}</Alert>}
      <Table variant="embedded" loading={tasks.busy && !tasks.value} items={tasks.value ? taskRows(tasks.value.rows) : []} trackBy="arn"
        header={<Header variant="h3" counter={tasks.value ? '(' + tasks.value.rows.length + ')' : undefined}
          actions={<Button iconName="refresh" ariaLabel={t('Refresh quantum tasks', '量子タスクを更新')} loading={tasks.busy} onClick={reloadTasks}/>}>{t('Quantum tasks', '量子タスク')}</Header>}
        empty={<Box textAlign="center">{t('No quantum tasks', '量子タスクなし')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Task ID', 'タスク ID'), cell: r => r.id, minWidth: 300},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 120},
          {id: 'shots', header: t('Shots', 'ショット数'), cell: r => String(r.shots), minWidth: 90},
          {id: 'created', header: t('Created', '作成日時'), cell: r => r.created, minWidth: 200},
          {id: 'results', header: t('Result file', '結果ファイル'), cell: r => r.results || '-', minWidth: 320},
        ]}/>
    </SpaceBetween>
  </Container>;
}
