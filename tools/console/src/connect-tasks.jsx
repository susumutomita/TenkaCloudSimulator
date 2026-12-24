import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {ConnectTasksView, formatTime, sampleFlow} from './connect-tasks.mjs';

// Amazon Connect instances, their flows and task contacts started on a flow.
export default function ConnectTasks({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [flowForm, setFlowForm] = useState({name: '', content: sampleFlow});
  const [task, setTask] = useState({flowId: '', name: '', attributes: ''});
  const [lookup, setLookup] = useState('');
  useEffect(() => {
    const current = new ConnectTasksView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.load();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const instance = state.instances?.find(item => item.Id === state.instanceId);
  const flows = state.flows || [];
  const flowOption = flows.find(flow => flow.Id === task.flowId);
  const contact = state.contact;
  const busy = state.creating || state.starting || state.stopping;
  return <SpaceBetween size="l">
    <Alert type="info">{t('A task contact runs its published flow once inside the simulator: contact attributes, attribute comparisons, a target queue, queueing and disconnect. No agent, telephony, chat or routing exists, a queued task stays active until it is stopped or 7 days pass, and other flow actions are refused when the flow is published.',
      'タスクコンタクトは公開済みフローをシミュレーター内で 1 回実行します（コンタクト属性、属性の比較、ターゲットキュー、キューへの転送、切断）。エージェント、電話、チャット、ルーティングはありません。キューに入ったタスクは停止されるか 7 日が経過するまでアクティブのままです。その他のフローアクションは公開時に拒否されます。')}</Alert>
    <Container header={<Header variant="h2" counter={state.instances ? '(' + state.instances.length + ')' : undefined}>{t('Instances', 'インスタンス')}</Header>}>
      <SpaceBetween size="m">
        {state.instancesError && <Alert type="error">{state.instancesError}</Alert>}
        <SelectableTable label={t('Instances', 'インスタンス')} rowName={item => (item.InstanceAlias ?? '') + ' ' + item.Id}
          items={state.instances || []} loading={state.instances === null} trackBy="Id" variant="embedded"
          selectedItems={instance ? [instance] : []} isItemDisabled={() => busy}
          onSelectionChange={e => {setTask({flowId: '', name: '', attributes: ''}); view.current.selectInstance(e.detail.selectedItems[0].Id);}}
          empty={t('No instances', 'インスタンスはありません')}
          columnDefinitions={[{id: 'alias', header: t('Alias', 'エイリアス'), minWidth: 160, cell: item => item.InstanceAlias ?? '-'},
            {id: 'id', header: t('Instance ID', 'インスタンス ID'), minWidth: 300, cell: item => item.Id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: item => item.InstanceStatus}]}/>
      </SpaceBetween>
    </Container>
    {state.instanceId && <Container header={<Header variant="h2" counter={state.flows ? '(' + flows.length + ')' : undefined}>{t('Flows', 'フロー')}</Header>}>
      <SpaceBetween size="m">
        {state.flowsError && <Alert type="error">{state.flowsError}</Alert>}
        <Table items={flows} loading={state.flows === null} trackBy="Id" variant="embedded" empty={t('No flows', 'フローはありません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.Name},
            {id: 'id', header: t('Flow ID', 'フロー ID'), minWidth: 300, cell: item => item.Id},
            {id: 'type', header: t('Type', '種類'), minWidth: 140, cell: item => item.ContactFlowType},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: item => item.ContactFlowStatus}]}/>
        <form onSubmit={e => {e.preventDefault(); view.current.createFlow(flowForm);}}>
          <SpaceBetween size="s">
            <FormField label={t('Flow name', 'フロー名')}><Input value={flowForm.name} disabled={busy} onChange={e => setFlowForm({...flowForm, name: e.detail.value})}/></FormField>
            <FormField label={t('Flow content (Flow language JSON)', 'フロー内容（Flow language の JSON）')}>
              <Textarea rows={10} value={flowForm.content} disabled={busy} onChange={e => setFlowForm({...flowForm, content: e.detail.value})}/></FormField>
            {state.createError && <Alert type="error">{state.createError}</Alert>}
            {state.created && <Alert type="success">{t('Published flow ', 'フローを公開しました: ')}{state.created}</Alert>}
            <Button formAction="submit" disabled={busy || !flowForm.name || !flowForm.content}>{t('Create and publish flow', 'フローを作成して公開')}</Button>
          </SpaceBetween>
        </form>
      </SpaceBetween>
    </Container>}
    {state.instanceId && <Container header={<Header variant="h2">{t('Task contact', 'タスクコンタクト')}</Header>}>
      <SpaceBetween size="m">
        <form onSubmit={e => {e.preventDefault(); view.current.start(task);}}>
          <SpaceBetween size="s">
            <FormField label={t('Flow', 'フロー')}>
              <Select selectedOption={flowOption ? {value: flowOption.Id, label: flowOption.Name} : null} disabled={busy}
                placeholder={t('Choose a flow', 'フローを選択')} options={flows.map(flow => ({value: flow.Id, label: flow.Name, description: flow.ContactFlowStatus}))}
                onChange={e => setTask({...task, flowId: e.detail.selectedOption.value})}/></FormField>
            <FormField label={t('Task name', 'タスク名')}><Input value={task.name} disabled={busy} onChange={e => setTask({...task, name: e.detail.value})}/></FormField>
            <FormField label={t('Attributes (key=value per line)', '属性（1 行に key=value）')}>
              <Textarea rows={3} value={task.attributes} disabled={busy} onChange={e => setTask({...task, attributes: e.detail.value})}/></FormField>
            {state.startError && <Alert type="error">{state.startError}</Alert>}
            <Button formAction="submit" variant="primary" disabled={busy || !task.flowId}>{t('Start task', 'タスクを開始')}</Button>
          </SpaceBetween>
        </form>
        <form onSubmit={e => {e.preventDefault(); if (lookup) view.current.describe(lookup);}}>
          <SpaceBetween size="s" direction="horizontal">
            <FormField label={t('Contact ID', 'コンタクト ID')}><Input value={lookup} disabled={busy} onChange={e => setLookup(e.detail.value)}/></FormField>
            <Button formAction="submit" disabled={busy || !lookup}>{t('Describe', '表示')}</Button>
          </SpaceBetween>
        </form>
        {state.contactId && (state.contactError ? <Alert type="error">{state.contactError}</Alert> : contact ? <SpaceBetween size="s">
          <KeyValuePairs columns={2} items={[
            {label: t('Contact ID', 'コンタクト ID'), value: contact.Id},
            {label: t('Name', '名前'), value: contact.Name ?? '-'},
            {label: t('Channel', 'チャネル'), value: contact.Channel},
            {label: t('Queue', 'キュー'), value: contact.QueueInfo?.Id ?? '-'},
            {label: t('Initiated', '開始日時'), value: formatTime(contact.InitiationTimestamp)},
            {label: t('Disconnected', '切断日時'), value: formatTime(contact.DisconnectTimestamp)},
            {label: t('Disconnect reason', '切断理由'), value: contact.DisconnectReason ?? '-'},
            {label: t('Attributes', '属性'), value: Object.entries(contact.Attributes ?? {}).map(([key, value]) => key + '=' + value).join(', ') || '-'}]}/>
          {state.stopError && <Alert type="error">{state.stopError}</Alert>}
          {!contact.DisconnectTimestamp && <Button disabled={busy} onClick={() => view.current.stop()}>{t('Stop contact', 'コンタクトを停止')}</Button>}
        </SpaceBetween> : t('Loading', '読み込み中'))}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
