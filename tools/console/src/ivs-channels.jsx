import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {ivsCall, ivsChannelRows, ivsCreateInput, ivsKeyRows, ivsMask, ivsPages, ivsStreamState, ivsTypes, latest} from './ivs-channels.mjs';

export default function IVSChannels({region, request, onPending}) {
  const {t} = useLocale();
  const [channels, setChannels] = useState({items: [], truncated: false});
  const [listError, setListError] = useState(null);
  const [picked, setPicked] = useState(null);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState(null);
  const [form, setForm] = useState({name: '', type: 'STANDARD', latency: 'LOW', authorized: false});
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const details = useRef(latest());
  const active = useRef(null);
  useEffect(() => () => {if (active.current) active.current.abort();}, []);
  async function loadList(signal) {
    try {
      const result = await ivsPages(request, region, 'ListChannels', {}, 'channels', signal);
      setChannels({items: ivsChannelRows(result.items), truncated: result.truncated});
      setListError(null);
    } catch (error) {if (!signal?.aborted) setListError(error.message);}
  }
  useEffect(() => {const c = new AbortController(); loadList(c.signal); return () => c.abort();}, []);
  // A selection change aborts the previous detail load and only the newest applies.
  async function loadDetail(channel) {
    const ticket = details.current.begin();
    if (active.current) active.current.abort();
    setDetail(null); setDetailError(null);
    if (!channel) return;
    const controller = new AbortController();
    active.current = controller;
    try {
      const keys = await ivsPages(request, region, 'ListStreamKeys', {channelArn: channel.arn}, 'streamKeys', controller.signal);
      const state = await ivsStreamState(request, region, channel.arn, controller.signal);
      if (details.current.current(ticket)) setDetail({arn: channel.arn, keys: ivsKeyRows(keys.items), state});
    } catch (error) {
      if (details.current.current(ticket) && !controller.signal.aborted) setDetailError(error.message);
    }
  }
  async function write(work, message) {
    if (busy) return;
    setBusy(true); onPending(true); setFeedback(null);
    try {const note = await work(); setFeedback({type: 'success', message: note || message});}
    catch (error) {setFeedback({type: 'error', message: error.message});}
    finally {setBusy(false); onPending(false); await loadList(); if (picked) loadDetail(picked);}
  }
  const create = () => write(async () => {
    const out = await ivsCall(request, region, 'CreateChannel', ivsCreateInput(form));
    setForm(f => ({...f, name: ''}));
    return t('Channel created; stream key ', 'チャネルを作成しました。ストリームキー ') + ivsMask(out.streamKey?.value);
  });
  const remove = () => {const target = picked; write(async () => {
    await ivsCall(request, region, 'DeleteChannel', {arn: target.arn}); setPicked(null); loadDetail(null);
  }, t('Channel deleted', 'チャネルを削除しました'));};
  const resetKey = () => {const target = picked, keys = detail?.arn === target.arn ? detail.keys : []; write(async () => {
    for (const key of keys) await ivsCall(request, region, 'DeleteStreamKey', {arn: key.arn});
    const out = await ivsCall(request, region, 'CreateStreamKey', {channelArn: target.arn});
    return t('New stream key ', '新しいストリームキー ') + ivsMask(out.streamKey?.value);
  });};
  return <Container header={<Header variant="h2" counter={'(' + channels.items.length + (channels.truncated ? '+' : '') + ')'}
      description={t('No ingest or playback server exists: channels never go live and report no ingest endpoint or playback URL.',
        'インジェストや再生のサーバーはありません。チャネルはライブにならず、インジェストエンドポイントや再生 URL は返しません。')}>{t('IVS channels', 'IVS チャネル')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error">{listError}</Alert>}
      <Table items={channels.items} trackBy="arn" selectionType="single" selectedItems={picked ? [picked] : []}
        empty={t('No channels', 'チャネルはありません')}
        onSelectionChange={({detail: d}) => {const next = d.selectedItems[0] || null; setPicked(next); loadDetail(next);}}
        ariaLabels={{selectionGroupLabel: t('Select a channel', 'チャネルを選択'), itemSelectionLabel: (_, item) => item.name || item.id, allItemsSelectionLabel: () => t('Select', '選択')}}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 150, cell: row => row.name || '—'},
          {id: 'id', header: t('Channel ID', 'チャネル ID'), minWidth: 150, cell: row => row.id},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 130, cell: row => row.type},
          {id: 'latency', header: t('Latency', 'レイテンシー'), minWidth: 110, cell: row => row.latency},
          {id: 'recording', header: t('Recording', '録画'), minWidth: 140, cell: row => row.recording || '—'}]}/>
      {detailError && <Alert type="error">{detailError}</Alert>}
      {picked && detail?.arn === picked.arn && <SpaceBetween size="xs">
        <div>{t('Stream state: ', 'ストリーム状態: ') + (detail.state === 'OFFLINE' ? t('offline (ChannelNotBroadcasting)', 'オフライン（ChannelNotBroadcasting）') : detail.state)}</div>
        <div>{t('Stream keys: ', 'ストリームキー: ') + (detail.keys.map(k => k.id).join(', ') || t('none', 'なし'))}</div>
      </SpaceBetween>}
      <SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={busy} onClick={() => {loadList(); if (picked) loadDetail(picked);}}/>
        <Button disabled={busy || !picked || detail?.arn !== picked?.arn} onClick={resetKey}>{t('Replace stream key', 'ストリームキーを再発行')}</Button>
        <Button disabled={busy || !picked} onClick={remove}>{t('Delete channel', 'チャネルを削除')}</Button>
      </SpaceBetween>
      <Header variant="h3">{t('Create a channel', 'チャネルを作成')}</Header>
      <FormField label={t('Name', '名前')}><Input value={form.name} disabled={busy} onChange={({detail: d}) => setForm(f => ({...f, name: d.value}))}/></FormField>
      <FormField label={t('Type', 'タイプ')}><Select selectedOption={{value: form.type, label: form.type}} disabled={busy}
        options={ivsTypes.map(v => ({value: v, label: v}))} onChange={({detail: d}) => setForm(f => ({...f, type: d.selectedOption.value}))}/></FormField>
      <FormField label={t('Latency mode', 'レイテンシーモード')}><Select selectedOption={{value: form.latency, label: form.latency}} disabled={busy}
        options={['LOW', 'NORMAL'].map(v => ({value: v, label: v}))} onChange={({detail: d}) => setForm(f => ({...f, latency: d.selectedOption.value}))}/></FormField>
      <Checkbox checked={form.authorized} disabled={busy} onChange={({detail: d}) => setForm(f => ({...f, authorized: d.checked}))}>{t('Private channel (playback authorization)', 'プライベートチャネル（再生認可）')}</Checkbox>
      <Button variant="primary" disabled={busy} onClick={create}>{t('Create channel', 'チャネルを作成')}</Button>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
