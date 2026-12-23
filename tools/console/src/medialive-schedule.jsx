import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {ScheduleView, kindText, startText, validName, validTime} from './medialive-schedule.mjs';

// The schedule of a MediaLive channel: list, add an input switch, delete.
export default function MediaLiveSchedule({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [selected, setSelected] = useState([]);
  const [form, setForm] = useState({name: '', time: '', attachment: ''});
  useEffect(() => {
    const current = new ScheduleView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.load();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const channel = state.channels?.find(item => item.id === state.channel);
  const attachments = view.current?.attachments() ?? [];
  const ready = validName(form.name) && validTime(form.time) && attachments.includes(form.attachment);
  return <SpaceBetween size="l">
    <Alert type="info">{t('No channel runs in the simulator, so schedule actions are stored and validated but never execute. StartChannel and StopChannel return HTTP 501.',
      'シミュレーターではチャネルが実行されないため、スケジュールのアクションは検証して保存されるだけで実行されません。StartChannel と StopChannel は HTTP 501 を返します。')}</Alert>
    <Container header={<Header variant="h2" counter={state.channels ? '(' + state.channels.length + ')' : undefined}>{t('Channel schedules', 'チャネルのスケジュール')}</Header>}>
      <SpaceBetween size="m">
        {state.listError && <Alert type="error">{state.listError}</Alert>}
        <SelectableTable label={t('Channel schedules', 'チャネルのスケジュール')} rowName={item => (item.name ?? '') + ' ' + item.id}
          items={state.channels || []} loading={state.channels === null} trackBy="id" variant="embedded"
          selectedItems={channel ? [channel] : []} empty={t('No channels', 'チャネルはありません')}
          onSelectionChange={e => {if (!state.busy) {setSelected([]); view.current.select(e.detail.selectedItems[0].id);}}}
          columnDefinitions={[{id: 'id', header: t('Channel ID', 'チャネル ID'), minWidth: 120, cell: item => item.id},
            {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name ?? '-'},
            {id: 'state', header: t('State', '状態'), minWidth: 90, cell: item => item.state},
            {id: 'inputs', header: t('Input attachments', '入力アタッチメント'), minWidth: 200, cell: item => (item.inputAttachments ?? []).map(a => a.inputAttachmentName || a.inputId).join(', ') || '-'}]}/>
      </SpaceBetween>
    </Container>
    {channel && <Container header={<Header variant="h2" counter={state.actions ? '(' + state.actions.length + ')' : undefined}
      actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={state.busy || !selected.length} onClick={() => view.current.deleteActions(selected.map(item => item.actionName)).then(() => setSelected([]))}>{t('Delete actions', 'アクションを削除')}</Button>
        <Button disabled={state.busy || !state.actions?.length} onClick={() => view.current.clear()}>{t('Delete schedule', 'スケジュールを削除')}</Button>
      </SpaceBetween>}>{t('Schedule of ', 'スケジュール: ')}{channel.name ?? channel.id}</Header>}>
      <SpaceBetween size="m">
        {state.scheduleError && <Alert type="error">{state.scheduleError}</Alert>}
        <SelectableTable label={t('Schedule of ', 'スケジュール: ') + (channel.name ?? channel.id)} rowName={item => item.actionName} allLabel={t('All actions', 'すべてのアクション')}
          items={state.actions || []} loading={state.actions === null} trackBy="actionName" variant="embedded"
          selectedItems={selected} onSelectionChange={e => setSelected(e.detail.selectedItems)} empty={t('No actions', 'アクションはありません')}
          columnDefinitions={[{id: 'name', header: t('Action', 'アクション'), minWidth: 140, cell: item => item.actionName},
            {id: 'start', header: t('Start', '開始'), minWidth: 220, cell: startText},
            {id: 'kind', header: t('Setting', '設定'), minWidth: 200, cell: kindText}]}/>
        <form onSubmit={e => {e.preventDefault(); view.current.addSwitch(form.name, form.time, form.attachment).then(() => {if (!view.current.state.writeError) setForm({name: '', time: '', attachment: ''});});}}>
          <SpaceBetween size="s">
            <FormField label={t('Action name', 'アクション名')}><Input value={form.name} disabled={state.busy} onChange={e => setForm({...form, name: e.detail.value})}/></FormField>
            <FormField label={t('Start time (UTC)', '開始時刻 (UTC)')} errorText={form.time && !validTime(form.time) ? t('Use yyyy-mm-ddThh:mm:ss.nnnZ.', 'yyyy-mm-ddThh:mm:ss.nnnZ の形式で入力してください。') : undefined}>
              <Input value={form.time} placeholder="2030-01-01T00:00:00.000Z" disabled={state.busy} onChange={e => setForm({...form, time: e.detail.value})}/></FormField>
            <FormField label={t('Switch to input attachment', '切り替え先の入力アタッチメント')}>
              <Select selectedOption={form.attachment ? {value: form.attachment, label: form.attachment} : null} disabled={state.busy || !attachments.length}
                placeholder={attachments.length ? t('Choose an attachment', 'アタッチメントを選択') : t('The channel has no named attachment', '名前付きのアタッチメントがありません')}
                options={attachments.map(value => ({value, label: value}))} onChange={e => setForm({...form, attachment: e.detail.selectedOption.value})}/></FormField>
            <Button formAction="submit" variant="primary" disabled={state.busy || !ready}>{t('Add input switch', '入力切り替えを追加')}</Button>
          </SpaceBetween>
        </form>
        {state.writeError && <Alert type="error">{state.writeError}</Alert>}
        {state.message && <Alert type="success">{state.message}</Alert>}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
