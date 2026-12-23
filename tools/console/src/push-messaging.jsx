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
import Textarea from '@cloudscape-design/components/textarea';
import Toggle from '@cloudscape-design/components/toggle';
import {PushView, pushPlatforms} from './push-messaging.mjs';

const credentialFields = {GCM: ['ApiKey', 'ServiceJson'], APNS: ['Certificate', 'PrivateKey', 'TokenKey', 'TokenKeyId', 'TeamId', 'BundleId']};
const methods = {GCM: ['KEY', 'TOKEN'], APNS: ['CERTIFICATE', 'TOKEN']};
const emptyChannel = {enabled: true, method: ''};
const emptySend = {channel: 'GCM', addresses: '', title: '', body: ''};

// Projects of the Region, their push channels, a send form and the local
// delivery records the team operator can read and clear.
export default function PushMessaging({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [platform, setPlatform] = useState('GCM');
  const [channelForm, setChannelForm] = useState(emptyChannel);
  const [sendForm, setSendForm] = useState(emptySend);
  useEffect(() => {
    const current = new PushView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.loadApps();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const selected = state.apps?.find(app => app.Id === state.app);
  const busy = state.saving || state.sending || state.clearing;
  const channel = state.channels[platform];
  return <SpaceBetween size="l">
    <Alert type="info">{t('AWS End User Messaging Push in the simulator: no request reaches Apple or Google and no device is contacted. Channel credentials are checked for completeness and not stored. SUCCESSFUL means delivery to the local sink of this team; endpoints, campaigns and templates are not available.',
      'シミュレーターの AWS End User Messaging Push です。Apple や Google には接続せず、端末にも送信しません。チャネルの認証情報は項目がそろっているかだけを確認し、保存しません。SUCCESSFUL はこのチームのローカル受信先への配信を意味します。エンドポイント、キャンペーン、テンプレートは使えません。')}</Alert>
    <Container header={<Header variant="h2" counter={state.apps ? '(' + state.apps.length + ')' : undefined}
      actions={<Button disabled={busy} onClick={() => view.current.loadApps()}>{t('Refresh', '更新')}</Button>}>{t('Projects', 'プロジェクト')}</Header>}>
      <SpaceBetween size="s">
        {state.appsError && <Alert type="error">{state.appsError}</Alert>}
        <SelectableTable label={t('Projects', 'プロジェクト')} rowName={app => app.Name + ' ' + app.Id}
          items={state.apps || []} loading={state.apps === null} trackBy="Id" variant="embedded"
          selectedItems={selected ? [selected] : []} isItemDisabled={() => busy}
          onSelectionChange={e => view.current.selectApp(e.detail.selectedItems[0].Id)} empty={t('No projects', 'プロジェクトはありません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: app => app.Name},
            {id: 'id', header: t('Project ID', 'プロジェクト ID'), minWidth: 300, cell: app => app.Id},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 220, cell: app => app.CreationDate ?? '-'}]}/>
      </SpaceBetween>
    </Container>
    {state.app && <Container header={<Header variant="h2">{t('Push channels', 'プッシュチャネル')}</Header>}>
      <SpaceBetween size="m">
        {state.channelsError && <Alert type="error">{state.channelsError}</Alert>}
        <Table items={pushPlatforms.map(name => ({name, channel: state.channels[name]}))} trackBy="name" variant="embedded"
          columnDefinitions={[{id: 'platform', header: t('Channel', 'チャネル'), minWidth: 100, cell: row => row.name === 'GCM' ? 'GCM (FCM)' : 'APNs'},
            {id: 'state', header: t('State', '状態'), minWidth: 140, cell: row => row.channel === undefined ? '-' : row.channel === null ? t('Not configured', '未設定') : row.channel.Enabled ? t('Enabled', '有効') : t('Disabled', '無効')},
            {id: 'method', header: t('Authentication', '認証方式'), minWidth: 140, cell: row => row.channel?.DefaultAuthenticationMethod ?? '-'},
            {id: 'version', header: t('Version', 'バージョン'), minWidth: 90, cell: row => row.channel?.Version ?? '-'}]}/>
        <FormField label={t('Channel to configure', '設定するチャネル')}>
          <Select selectedOption={{value: platform, label: platform}} options={pushPlatforms.map(value => ({value, label: value}))}
            onChange={e => {setPlatform(e.detail.selectedOption.value); setChannelForm(emptyChannel);}}/></FormField>
        <Toggle checked={channelForm.enabled} onChange={e => setChannelForm({...channelForm, enabled: e.detail.checked})}>{t('Enabled', '有効')}</Toggle>
        <FormField label={t('Default authentication method (optional)', '既定の認証方式（任意）')}>
          <Select selectedOption={channelForm.method ? {value: channelForm.method, label: channelForm.method} : null} placeholder={t('Keep or use the default', '現在の値または既定値')}
            options={methods[platform].map(value => ({value, label: value}))} onChange={e => setChannelForm({...channelForm, method: e.detail.selectedOption.value})}/></FormField>
        {credentialFields[platform].map(name => <FormField key={platform + name} label={name}>
          {name === 'ServiceJson' || name === 'Certificate' || name === 'PrivateKey' || name === 'TokenKey' ?
            <Textarea value={channelForm[name] ?? ''} onChange={e => setChannelForm({...channelForm, [name]: e.detail.value})}/> :
            <Input value={channelForm[name] ?? ''} onChange={e => setChannelForm({...channelForm, [name]: e.detail.value})}/>}</FormField>)}
        {state.saveError && <Alert type="error">{state.saveError}</Alert>}
        {state.saved && <Alert type="success">{t('Saved the channel ', 'チャネルを保存しました: ')}{state.saved}</Alert>}
        <SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={busy} onClick={() => view.current.saveChannel(platform, channelForm).then(() => setChannelForm(emptyChannel))}>{t('Save channel', 'チャネルを保存')}</Button>
          <Button disabled={busy || !channel} onClick={() => view.current.deleteChannel(platform)}>{t('Delete channel', 'チャネルを削除')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>}
    {state.app && <Container header={<Header variant="h2">{t('Send push message', 'プッシュメッセージを送信')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Channel type', 'チャネルの種類')}>
          <Select selectedOption={{value: sendForm.channel, label: sendForm.channel}} options={pushPlatforms.map(value => ({value, label: value}))}
            onChange={e => setSendForm({...sendForm, channel: e.detail.selectedOption.value})}/></FormField>
        <FormField label={t('Device addresses, one per line', '端末アドレス（1 行に 1 件）')}>
          <Textarea value={sendForm.addresses} onChange={e => setSendForm({...sendForm, addresses: e.detail.value})}/></FormField>
        <FormField label={t('Title', 'タイトル')}><Input value={sendForm.title} onChange={e => setSendForm({...sendForm, title: e.detail.value})}/></FormField>
        <FormField label={t('Body', '本文')}><Textarea value={sendForm.body} onChange={e => setSendForm({...sendForm, body: e.detail.value})}/></FormField>
        {state.sendError && <Alert type="error">{state.sendError}</Alert>}
        {state.sent && <Table items={Object.entries(state.sent).map(([address, result]) => ({address, ...result}))} trackBy="address" variant="embedded"
          columnDefinitions={[{id: 'address', header: t('Address', 'アドレス'), minWidth: 200, cell: r => r.address},
            {id: 'status', header: t('Delivery status', '配信状態'), minWidth: 170, cell: r => r.DeliveryStatus},
            {id: 'message', header: t('Status message', 'メッセージ'), minWidth: 260, cell: r => r.StatusMessage ?? '-'}]}/>}
        <Button variant="primary" disabled={busy} onClick={() => view.current.send(sendForm)}>{t('Send', '送信')}</Button>
      </SpaceBetween>
    </Container>}
    {state.app && <Container header={<Header variant="h2" counter={state.records ? '(' + state.records.length + ')' : undefined}
      actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={busy} onClick={() => view.current.loadRecords(state.app)}>{t('Refresh', '更新')}</Button>
        <Button disabled={busy || !state.records?.length} onClick={() => view.current.clearRecords()}>{t('Clear records', '記録を消去')}</Button>
      </SpaceBetween>}>{t('Local delivery records', 'ローカルの配信記録')}</Header>}>
      <SpaceBetween size="s">
        {state.recordsError && <Alert type="error">{state.recordsError}</Alert>}
        <Table items={state.records || []} loading={state.records === null} trackBy={r => r.recordedAt + r.requestId + r.address} variant="embedded"
          empty={t('No delivery records', '配信記録はありません')}
          columnDefinitions={[{id: 'time', header: t('Recorded', '記録日時'), minWidth: 220, cell: r => r.recordedAt},
            {id: 'address', header: t('Address', 'アドレス'), minWidth: 200, cell: r => r.address},
            {id: 'channel', header: t('Channel', 'チャネル'), minWidth: 90, cell: r => r.channelType},
            {id: 'status', header: t('Delivery status', '配信状態'), minWidth: 170, cell: r => r.deliveryStatus},
            {id: 'payload', header: t('Payload', 'ペイロード'), minWidth: 260, cell: r => <code style={{overflowWrap: 'anywhere'}}>{JSON.stringify(r.payload)}</code>}]}/>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
