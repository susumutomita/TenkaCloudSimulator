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
import {ChannelView, MeetingView, mediaRegions, validArn, validExternal, validMeetingId, validName} from './chime-sdk.mjs';

function useView(Kind, request, region) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  useEffect(() => {
    const current = new Kind(request, region, setState);
    view.current = current;
    setState(current.state);
    return () => current.dispose();
  }, [Kind, request, region]);
  return [view, state];
}

const option = value => ({value, label: value});

function Meetings({region, request, t}) {
  const [view, state] = useView(MeetingView, request, region);
  const [form, setForm] = useState({external: '', media: mediaRegions.includes(region) ? region : 'us-east-1', open: '', attendee: ''});
  if (!state) return null;
  const busy = state.writing;
  const m = state.meeting;
  return <SpaceBetween size="l">
    <Alert type="info">{t('Meetings and attendees are records only: the simulator has no media server, so a meeting has no media placement, the join token of an attendee is accepted by nothing, and transcription is not served. The API lists no meetings; open one by its ID.',
      '会議と参加者は記録だけです。シミュレーターにはメディアサーバーがないため、会議にメディア配置はなく、参加者の参加トークンを受け付けるものもなく、文字起こしも提供されません。API は会議を一覧しないため、ID で会議を開いてください。')}</Alert>
    <Container header={<Header variant="h2">{t('Create or open a meeting', '会議の作成または表示')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('External meeting ID', '外部会議 ID')} errorText={form.external && !validExternal(form.external) ? t('Use 2 to 64 documented characters; aws: is reserved.', '規定の文字で 2〜64 文字にしてください。aws: は予約済みです。') : undefined}>
          <Input value={form.external} disabled={busy} onChange={e => setForm({...form, external: e.detail.value})}/></FormField>
        <FormField label={t('Media Region', 'メディアリージョン')}>
          <Select selectedOption={option(form.media)} disabled={busy} options={mediaRegions.map(option)} onChange={e => setForm({...form, media: e.detail.selectedOption.value})}/></FormField>
        <Button variant="primary" disabled={busy || !validExternal(form.external)} onClick={() => view.current.create(form.external, form.media)}>{t('Create meeting', '会議を作成')}</Button>
        <FormField label={t('Meeting ID', '会議 ID')}>
          <Input value={form.open} disabled={busy} onChange={e => setForm({...form, open: e.detail.value})}/></FormField>
        <Button disabled={busy || !validMeetingId(form.open)} onClick={() => view.current.open(form.open)}>{t('Open meeting', '会議を開く')}</Button>
        {state.notice === 'deleted' && <Alert type="success">{t('Meeting deleted', '会議を削除しました')}</Alert>}
      </SpaceBetween>
    </Container>
    {state.meetingId && <Container header={<Header variant="h2" actions={<Button disabled={busy || !m} onClick={() => view.current.deleteMeeting()}>{t('Delete meeting', '会議を削除')}</Button>}>{t('Meeting ', '会議 ')}{state.meetingId}</Header>}>
      <SpaceBetween size="m">
        {state.meetingError ? <Alert type="error">{state.meetingError}</Alert> : m ? <KeyValuePairs columns={2} items={[
          {label: t('External meeting ID', '外部会議 ID'), value: m.ExternalMeetingId},
          {label: t('Media Region', 'メディアリージョン'), value: m.MediaRegion},
          {label: 'ARN', value: m.MeetingArn},
          {label: t('Media placement', 'メディア配置'), value: t('None (no media server)', 'なし（メディアサーバーなし）')}]}/> : t('Loading', '読み込み中')}
        {state.notice === 'created' && <Alert type="success">{t('Meeting created', '会議を作成しました')}</Alert>}
        {state.attendeeError && <Alert type="error">{state.attendeeError}</Alert>}
        <Table items={state.attendees || []} loading={state.attendees === null} trackBy="AttendeeId" variant="embedded"
          header={<Header variant="h3" counter={state.attendees ? '(' + state.attendees.length + ')' : undefined}>{t('Attendees', '参加者')}</Header>}
          empty={t('No attendees', '参加者はいません')}
          columnDefinitions={[{id: 'external', header: t('External user ID', '外部ユーザー ID'), minWidth: 160, cell: a => a.ExternalUserId},
            {id: 'id', header: t('Attendee ID', '参加者 ID'), minWidth: 280, cell: a => a.AttendeeId},
            {id: 'remove', header: '', minWidth: 100, cell: a => <Button variant="inline-link" disabled={busy} onClick={() => view.current.removeAttendee(a.AttendeeId)}>{t('Remove', '削除')}</Button>}]}/>
        <FormField label={t('External user ID', '外部ユーザー ID')}><Input value={form.attendee} disabled={busy} onChange={e => setForm({...form, attendee: e.detail.value})}/></FormField>
        <Button disabled={busy || !m || !validExternal(form.attendee)} onClick={() => view.current.addAttendee(form.attendee)}>{t('Add attendee', '参加者を追加')}</Button>
      </SpaceBetween>
    </Container>}
    {state.writeError && <Alert type="error">{state.writeError}</Alert>}
  </SpaceBetween>;
}

function Channels({region, request, t}) {
  const [view, state] = useView(ChannelView, request, region);
  const [form, setForm] = useState({instance: '', bearer: '', name: '', mode: 'UNRESTRICTED', privacy: 'PUBLIC', member: ''});
  if (!state) return null;
  const busy = state.writing;
  const selected = state.channels?.find(c => c.ChannelArn === state.channelArn);
  return <SpaceBetween size="l">
    <Alert type="info">{t('Channels and memberships are records only: no message is sent or stored and no messaging session exists. Every call is made as the AppInstanceUser named as bearer; only PUBLIC channels are listed.',
      'チャネルとメンバーシップは記録だけです。メッセージは送信も保存もされず、メッセージングセッションもありません。すべての呼び出しはベアラーとして指定した AppInstanceUser として行われ、一覧には PUBLIC チャネルだけが表示されます。')}</Alert>
    <Container header={<Header variant="h2">{t('App instance and bearer', 'アプリインスタンスとベアラー')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('App instance ARN', 'アプリインスタンス ARN')}><Input value={form.instance} disabled={busy} onChange={e => setForm({...form, instance: e.detail.value})}/></FormField>
        <FormField label={t('Bearer AppInstanceUser ARN', 'ベアラーの AppInstanceUser ARN')}><Input value={form.bearer} disabled={busy} onChange={e => setForm({...form, bearer: e.detail.value})}/></FormField>
        <Button disabled={busy || !validArn(form.instance) || !validArn(form.bearer)} onClick={() => view.current.scope(form.instance, form.bearer)}>{t('Load channels', 'チャネルを読み込む')}</Button>
      </SpaceBetween>
    </Container>
    {state.instance && <Container header={<Header variant="h2" counter={state.channels ? '(' + state.channels.length + ')' : undefined}
      actions={<Button disabled={busy || !state.channelArn} onClick={() => view.current.deleteChannel()}>{t('Delete channel', 'チャネルを削除')}</Button>}>{t('Channels', 'チャネル')}</Header>}>
      <SpaceBetween size="m">
        {state.channelError && <Alert type="error">{state.channelError}</Alert>}
        <SelectableTable label={t('Channels', 'チャネル')} rowName={c => c.Name + ' ' + c.ChannelArn.split('/').pop()}
          items={state.channels || []} loading={state.channels === null} trackBy="ChannelArn" variant="embedded"
          selectedItems={selected ? [selected] : []} isItemDisabled={() => busy} onSelectionChange={e => view.current.select(e.detail.selectedItems[0].ChannelArn)}
          empty={t('No channels', 'チャネルはありません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 140, cell: c => c.Name},
            {id: 'mode', header: t('Mode', 'モード'), minWidth: 130, cell: c => c.Mode},
            {id: 'privacy', header: t('Privacy', 'プライバシー'), minWidth: 100, cell: c => c.Privacy},
            {id: 'arn', header: 'ARN', minWidth: 280, cell: c => c.ChannelArn}]}/>
        <FormField label={t('Channel name', 'チャネル名')}><Input value={form.name} disabled={busy} onChange={e => setForm({...form, name: e.detail.value})}/></FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Select selectedOption={option(form.mode)} disabled={busy} options={['UNRESTRICTED', 'RESTRICTED'].map(option)} onChange={e => setForm({...form, mode: e.detail.selectedOption.value})}/>
          <Select selectedOption={option(form.privacy)} disabled={busy} options={['PUBLIC', 'PRIVATE'].map(option)} onChange={e => setForm({...form, privacy: e.detail.selectedOption.value})}/>
          <Button variant="primary" disabled={busy || !validName(form.name)} onClick={() => view.current.createChannel(form.name, form.mode, form.privacy)}>{t('Create channel', 'チャネルを作成')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>}
    {state.channelArn && <Container header={<Header variant="h2" counter={state.members ? '(' + state.members.length + ')' : undefined}>{t('Members of ', 'メンバー: ')}{selected?.Name ?? state.channelArn}</Header>}>
      <SpaceBetween size="m">
        {state.memberError && <Alert type="error">{state.memberError}</Alert>}
        <Table items={state.members || []} loading={state.members === null} trackBy={m => m.Member.Arn} variant="embedded" empty={t('No members', 'メンバーはいません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 140, cell: m => m.Member.Name ?? '-'},
            {id: 'arn', header: 'ARN', minWidth: 280, cell: m => m.Member.Arn},
            {id: 'remove', header: '', minWidth: 100, cell: m => <Button variant="inline-link" disabled={busy} onClick={() => view.current.removeMember(m.Member.Arn)}>{t('Remove', '削除')}</Button>}]}/>
        <FormField label={t('Member AppInstanceUser ARN', 'メンバーの AppInstanceUser ARN')}><Input value={form.member} disabled={busy} onChange={e => setForm({...form, member: e.detail.value})}/></FormField>
        <Button disabled={busy || !validArn(form.member)} onClick={() => view.current.addMember(form.member)}>{t('Add member', 'メンバーを追加')}</Button>
      </SpaceBetween>
    </Container>}
    {state.writeError && <Alert type="error">{state.writeError}</Alert>}
  </SpaceBetween>;
}

// Amazon Chime SDK meetings or messaging channels, chosen by the catalog model.
export default function ChimeSDK({model, region, request, t}) {
  return model === 'chime-sdk-meetings' ? <Meetings region={region} request={request} t={t}/> : <Channels region={region} request={request} t={t}/>;
}
