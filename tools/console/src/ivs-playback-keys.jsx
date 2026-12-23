import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {ivsCall, ivsImportInput, ivsPages, ivsPlaybackKeyRows} from './ivs-channels.mjs';

// The list holds no fingerprint, so the selected key pair is read on its own.
export default function IVSPlaybackKeys({region, request, onPending}) {
  const {t} = useLocale();
  const [keys, setKeys] = useState(null);
  const [listError, setListError] = useState(null);
  const [picked, setPicked] = useState(null);
  const [form, setForm] = useState({name: '', material: ''});
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => {run(load); return () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}};}, []);
  // One request chain runs at a time, and none reports after the panel closed.
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController(), open = () => active.current === controller;
    active.current = controller; setBusy(true); onPending(true);
    try {await work(controller.signal, open);}
    catch (error) {if (open()) setFeedback({type: 'error', message: error.message});}
    finally {if (open()) {active.current = null; setBusy(false); onPending(false);}}
  }
  // A failed list keeps its own message, so it never hides the result of a write.
  async function load(signal, open) {
    try {
      const rows = ivsPlaybackKeyRows((await ivsPages(request, region, 'ListPlaybackKeyPairs', {}, 'keyPairs', signal)).items);
      if (open()) {setKeys(rows); setListError(null);}
    } catch (error) {if (open()) setListError(error.message);}
  }
  const refresh = () => {setFeedback(null); run(load);};
  const pick = item => run(async (signal, open) => {
    setPicked(null); setFeedback(null);
    const {keyPair} = await ivsCall(request, region, 'GetPlaybackKeyPair', {arn: item.arn}, signal);
    if (open()) setPicked(ivsPlaybackKeyRows([keyPair])[0]);
  });
  const save = () => run(async (signal, open) => {
    setFeedback(null);
    const {keyPair} = await ivsCall(request, region, 'ImportPlaybackKeyPair', ivsImportInput(form), signal);
    if (!open()) return;
    setForm({name: '', material: ''}); setPicked(ivsPlaybackKeyRows([keyPair])[0]);
    setFeedback({type: 'success', message: t('Public key imported', '公開鍵をインポートしました')});
    await load(signal, open);
  });
  const remove = () => run(async (signal, open) => {
    setFeedback(null);
    await ivsCall(request, region, 'DeletePlaybackKeyPair', {arn: picked.arn}, signal);
    if (!open()) return;
    setPicked(null); setFeedback({type: 'success', message: t('Playback key deleted', '再生キーを削除しました')});
    await load(signal, open);
  });
  return <Container header={<Header variant="h2" counter={keys ? '(' + keys.length + '/3)' : undefined}
      actions={<Button disabled={busy} onClick={refresh}>{t('Refresh playback keys', '再生キーを更新')}</Button>}
      description={t('Public keys for the playback tokens of private channels. Nothing here verifies a token, because no playback server exists.',
        'プライベートチャネルの再生トークン用の公開鍵です。再生サーバーがないため、トークンの検証は行いません。')}>{t('Playback keys', '再生キー')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error">{listError}</Alert>}
      <Table items={keys || []} trackBy="arn" variant="embedded" selectionType="single" loading={busy && !keys} loadingText={t('Loading', '読み込み中')}
        selectedItems={picked && keys ? keys.filter(row => row.arn === picked.arn) : []}
        onSelectionChange={({detail}) => detail.selectedItems[0] && pick(detail.selectedItems[0])}
        ariaLabels={{selectionGroupLabel: t('Select a playback key', '再生キーを選択'), itemSelectionLabel: (_, item) => item.name || item.id, allItemsSelectionLabel: () => t('Select', '選択')}}
        empty={<Box textAlign="center">{keys ? t('No playback keys in this Region', 'このリージョンに再生キーはありません') : t('The playback keys have not been read', '再生キーを読み込めていません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 150, cell: row => row.name || '—'},
          {id: 'id', header: t('Key ID', 'キー ID'), minWidth: 150, cell: row => row.id},
          {id: 'tags', header: t('Tags', 'タグ'), minWidth: 150, cell: row => row.tags || '—'}]}/>
      {picked && <Box>{t('Fingerprint: ', 'フィンガープリント: ')}<Box variant="code">{picked.fingerprint}</Box></Box>}
      <Button disabled={busy || !picked} onClick={remove}>{t('Delete playback key', '再生キーを削除')}</Button>
      <Header variant="h3">{t('Import a public key', '公開鍵をインポート')}</Header>
      <FormField label={t('Key name', 'キー名')} constraintText={t('Optional. Up to 128 letters, numbers, hyphens and underscores.', '任意。英数字、ハイフン、アンダースコアで 128 文字まで。')}>
        <Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
      <FormField label={t('Public key (PEM)', '公開鍵 (PEM)')} constraintText={t('An ECDSA public key on P-384. Never paste the private key.', 'P-384 の ECDSA 公開鍵。秘密鍵は貼り付けないでください。')}>
        <Textarea value={form.material} disabled={busy} rows={6} spellcheck={false} onChange={({detail}) => setForm(f => ({...f, material: detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy || !form.material.trim()} onClick={save}>{t('Import public key', '公開鍵をインポート')}</Button>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
