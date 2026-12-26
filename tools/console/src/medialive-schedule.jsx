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
import SelectableTable from './selectable-table.jsx';
import {ScheduleView, kindText, startText, validName, validTime} from './medialive-schedule.mjs';

// The schedule of a MediaLive channel: list, add an input switch, delete. Its
// alerts say why it did not start or what it cannot do.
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
    <Alert type="info">{t('The simulator encodes nothing: a channel can start when it only passes Dolby audio through to audio-only HLS outputs in Amazon S3. Video and AAC do not work: a channel that needs an encoder says why it does not start.',
      'シミュレーターにはエンコーダーがありません。Dolby 音声をそのまま Amazon S3 の音声だけの HLS 出力へ渡すチャネルだけを開始できます。映像と AAC は動きません。エンコードが必要なチャネルは、開始できない理由を返します。')}</Alert>
    <Container header={<Header variant="h2" counter={state.channels ? '(' + state.channels.length + ')' : undefined}
      actions={<SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" ariaLabel={t('Refresh channels', 'チャネルを更新')} disabled={state.busy} onClick={() => view.current.load()}/>
        <Button disabled={state.busy || channel?.state !== 'IDLE'} onClick={() => view.current.run('start')}>{t('Start channel', 'チャネルを開始')}</Button>
        <Button disabled={state.busy || !channel || ['IDLE', 'STOPPING'].includes(channel.state)} onClick={() => view.current.run('stop')}>{t('Stop channel', 'チャネルを停止')}</Button>
      </SpaceBetween>}>{t('Channel schedules', 'チャネルのスケジュール')}</Header>}>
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
    {channel && <Container header={<Header variant="h2" counter={state.alerts ? '(' + state.alerts.length + ')' : undefined}
      description={t('Why the channel did not start, or what it cannot read or write. A cleared alert stays for 5 minutes.', 'チャネルが開始しなかった理由や、読み書きできないものを示します。解消したアラートは 5 分間残ります。')}
      actions={<Button iconName="refresh" ariaLabel={t('Refresh alerts', 'アラートを更新')} disabled={state.busy} onClick={() => view.current.load()}/>}>{t('Alerts of ', 'アラート: ')}{channel.name ?? channel.id}</Header>}>
      <SpaceBetween size="m">
        {state.alertError && <Alert type="error">{state.alertError}</Alert>}
        <Table items={state.alerts || []} loading={state.alerts === null} trackBy="id" variant="embedded" wrapLines empty={t('No alerts', 'アラートはありません')}
          ariaLabels={{tableLabel: t('Alerts of ', 'アラート: ') + (channel.name ?? channel.id)}}
          columnDefinitions={[{id: 'type', header: t('Alert', 'アラート'), minWidth: 180, cell: item => item.alertType},
            {id: 'state', header: t('State', '状態'), minWidth: 100, cell: item => item.state},
            {id: 'pipeline', header: t('Pipeline', 'パイプライン'), minWidth: 110, cell: item => item.pipelineId},
            {id: 'message', header: t('Message', 'メッセージ'), minWidth: 320, cell: item => item.message},
            {id: 'set', header: t('Set', '発生'), minWidth: 200, cell: item => item.setTimestamp},
            {id: 'cleared', header: t('Cleared', '解消'), minWidth: 200, cell: item => item.clearedTimestamp ?? '-'}]}/>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
