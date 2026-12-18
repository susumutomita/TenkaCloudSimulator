import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {mtErrorMessages, mtErrorState, mtInitialize, mtKeep, mtList, mtPlay} from './mediatailor-playback.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Playback sessions of one playback configuration: the endpoints the API
// returned, a server-side session that shows the rewritten playlist, and a
// client-side session's URLs. No ad is inserted and no ad server is called.
export default function MediaTailorPlayback({region, request}) {
  const {t} = useLocale();
  const [list, setList] = useState(null), [chosen, setChosen] = useState('');
  const [asset, setAsset] = useState('index.m3u8'), [output, setOutput] = useState(null);
  const [errors, setErrors] = useState({}), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const report = (source, message) => setErrors(current => mtErrorState(current, source, message));
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);

  useEffect(() => {
    const controller = new AbortController();
    report('configurations', '');
    mtList(request, region, controller.signal).then(found => {
      if (controller.signal.aborted) return;
      setList(found); setChosen(current => mtKeep(found.rows, current));
    }, cause => { if (!controller.signal.aborted) report('configurations', cause.message); });
    return () => controller.abort();
  }, [request, region, revision]);

  // A new selection cancels the playback request of the previous one.
  useEffect(() => { pending.current?.abort(); pending.current = null; setBusy(false); setOutput(null); report('playback', ''); }, [chosen]);

  const row = list?.rows.find(item => item.name === chosen);
  async function run(action) {
    if (!row || pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); report('playback', ''); setOutput(null);
    try {
      const result = action === 'server' ? await mtPlay(request, region, row, asset, controller.signal)
        : await mtInitialize(request, region, row, asset, controller.signal);
      if (!controller.signal.aborted) setOutput(action === 'server' ? {playlist: result} : result);
    } catch (cause) {
      if (!controller.signal.aborted) report('playback', cause.message);
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); }
    }
  }

  const options = (list?.rows || []).map(item => ({value: item.name, label: item.name, description: item.origin}));
  return <Container header={<Header variant="h2" description={t('Origin manifests are read from this simulator’s S3 buckets; no ad decision server is contacted and no ad is inserted.',
    'オリジンのマニフェストはこのシミュレーターの S3 バケットから読み取ります。広告判定サーバーには接続せず、広告は挿入しません。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Playback sessions', '再生セッション')}</Header>}>
    <SpaceBetween size="m">
      {mtErrorMessages(errors).map(item => <Alert key={item.source} type="error" header={t(...item.label)}>{item.message}</Alert>)}
      {!list && !errors.configurations && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {list?.truncated && <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>}
      {list && <FormField label={t('Playback configuration', '再生設定')}>
        <Select disabled={busy || options.length === 0} selectedOption={options.find(o => o.value === chosen) || null}
          placeholder={t('No playback configurations', '再生設定はありません')} options={options}
          onChange={({detail}) => setChosen(detail.selectedOption.value)}/></FormField>}
      {row && <ColumnLayout columns={2} variant="text-grid">
        <div><Box variant="awsui-key-label">{t('HLS manifest endpoint prefix', 'HLS マニフェストのエンドポイントプレフィックス')}</Box>{exact(row.hls || '-')}</div>
        <div><Box variant="awsui-key-label">{t('Session initialization prefix', 'セッション初期化のプレフィックス')}</Box>{exact(row.session || '-')}</div>
      </ColumnLayout>}
      {row && <ColumnLayout columns={3}>
        <FormField label={t('Asset path', 'アセットのパス')} constraintText={t('Appended to the content source URL, for example index.m3u8', 'コンテンツソースの URL に付加します。例: index.m3u8')}>
          <Input value={asset} disabled={busy} onChange={({detail}) => setAsset(detail.value)}/></FormField>
        <FormField label=" "><Button variant="primary" disabled={busy || !row.hls} onClick={() => run('server')}>{t('Play (server-side session)', '再生 (サーバー側セッション)')}</Button></FormField>
        <FormField label=" "><Button disabled={busy || !row.session} onClick={() => run('client')}>{t('Initialize client-side session', 'クライアント側セッションを初期化')}</Button></FormField>
      </ColumnLayout>}
      {output?.playlist && <FormField label={t('Rewritten playlist', '書き換えたプレイリスト')}>
        <Box variant="code"><pre style={{whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', margin: 0}}>{output.playlist}</pre></Box></FormField>}
      {output?.manifestUrl && <ColumnLayout columns={2} variant="text-grid">
        <div><Box variant="awsui-key-label">{t('Manifest URL', 'マニフェスト URL')}</Box>{exact(output.manifestUrl)}</div>
        <div><Box variant="awsui-key-label">{t('Tracking URL', 'トラッキング URL')}</Box>{exact(output.trackingUrl || '-')}</div>
      </ColumnLayout>}
    </SpaceBetween>
  </Container>;
}
