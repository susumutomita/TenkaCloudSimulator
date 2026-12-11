import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {allBots, createPagedLoader, deleteSession, getSession, lists, recognize, turnView, validSession} from './lex-conversation.mjs';

const empty = {rows: [], error: '', loading: true, page: 0, hasNext: false};

function PagedSection({loader, state, title, emptyText, columns}) {
  const {t} = useLocale();
  return <Table items={state.rows} trackBy="id" loading={state.loading} loadingText={t('Loading', '読み込み中')} variant="embedded"
    header={<Header variant="h3" counter={'(' + t('page ', 'ページ ') + (state.page + 1) + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" disabled={state.loading} onClick={loader.refresh}>{t('Refresh', '更新')}</Button>
      <Button disabled={state.loading || state.page === 0} onClick={loader.previous}>{t('Previous', '前へ')}</Button>
      <Button disabled={state.loading || !state.hasNext} onClick={loader.next}>{t('Next', '次へ')}</Button></SpaceBetween>}>{title}</Header>}
    empty={state.error ? <Alert type="error">{state.error}</Alert> : <Box textAlign="center">{emptyText}</Box>}
    columnDefinitions={columns}/>;
}

// BotDetail is mounted once per selected bot (key), so changing the bot stops
// every load and conversation of the previous one and clears what it showed.
function BotDetail({bot, region, request, onPending}) {
  const {t} = useLocale();
  const [locale, setLocale] = useState('en_US');
  const [versions, setVersions] = useState(empty);
  const [intents, setIntents] = useState(empty);
  const versionLoader = useMemo(() => createPagedLoader(request, region, lists.versions(bot), setVersions), [request, region, bot]);
  const intentLoader = useMemo(() => createPagedLoader(request, region, lists.intents(bot, locale), setIntents), [request, region, bot, locale]);
  useEffect(() => { versionLoader.refresh(); return () => versionLoader.stop(); }, [versionLoader]);
  useEffect(() => { intentLoader.refresh(); return () => intentLoader.stop(); }, [intentLoader]);
  const [alias, setAlias] = useState('');
  const [session, setSession] = useState('console-session');
  const [text, setText] = useState('');
  const [turn, setTurn] = useState(null);
  const [failure, setFailure] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => { if (active.current) { active.current.abort(); active.current = null; onPending(false); } }, []);
  async function talk(kind) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    // The target is fixed at the click; edits made while waiting do not change it.
    const target = {bot, alias: alias.trim(), locale, session: session.trim()};
    setBusy(true); setFailure(''); onPending(true);
    try {
      const body = kind === 'say' ? await recognize(request, region, target, text, controller.signal)
        : kind === 'get' ? await getSession(request, region, target, controller.signal)
        : await deleteSession(request, region, target, controller.signal);
      if (active.current !== controller) return;
      setTurn(kind === 'delete' ? null : turnView(body));
      if (kind === 'say') setText('');
    } catch (error) {
      if (active.current === controller) setFailure(error.message);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending(false); }
    }
  }
  const ready = alias.trim() !== '' && validSession(session.trim());
  return <SpaceBetween size="l">
    <PagedSection loader={versionLoader} state={versions} title={t('Bot versions', 'ボットのバージョン')} emptyText={t('No versions of this bot', 'このボットのバージョンはありません')}
      columns={[{id: 'name', header: t('Version', 'バージョン'), minWidth: 100, cell: r => r.name},
        {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: r => r.status},
        {id: 'description', header: t('Description', '説明'), minWidth: 200, cell: r => r.description || '-'}]}/>
    <FormField label={t('Locale', 'ロケール')}><Input value={locale} onChange={e => setLocale(e.detail.value.trim())}/></FormField>
    <PagedSection loader={intentLoader} state={intents} title={t('Intents (DRAFT)', 'インテント (DRAFT)')} emptyText={t('No intents in this locale', 'このロケールにインテントはありません')}
      columns={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
        {id: 'id', header: t('Intent ID', 'インテント ID'), minWidth: 140, cell: r => r.id},
        {id: 'status', header: t('Built-in', '組み込み'), minWidth: 160, cell: r => r.status || '-'}]}/>
    <Header variant="h3">{t('Test conversation', '会話のテスト')}</Header>
    <SpaceBetween direction="horizontal" size="s">
      <FormField label={t('Alias ID', 'エイリアス ID')}><Input value={alias} disabled={busy} onChange={e => setAlias(e.detail.value)}/></FormField>
      <FormField label={t('Session ID', 'セッション ID')}><Input value={session} disabled={busy} onChange={e => setSession(e.detail.value)}/></FormField>
    </SpaceBetween>
    <FormField label={t('Your message', 'メッセージ')}><Input value={text} disabled={busy} onChange={e => setText(e.detail.value)}/></FormField>
    <SpaceBetween direction="horizontal" size="s">
      <Button variant="primary" disabled={busy || !ready || !text.trim()} onClick={() => talk('say')}>{t('Send', '送信')}</Button>
      <Button disabled={busy || !ready} onClick={() => talk('get')}>{t('Get session', 'セッションを取得')}</Button>
      <Button disabled={busy || !ready} onClick={() => talk('delete')}>{t('Delete session', 'セッションを削除')}</Button>
    </SpaceBetween>
    {failure && <Alert type="error">{failure}</Alert>}
    {turn && <KeyValuePairs columns={2} items={[
      {label: t('Bot says', 'ボットの応答'), value: turn.messages.join(' ') || '-'},
      {label: t('Dialog action', 'ダイアログアクション'), value: turn.action + (turn.slotToElicit ? ' (' + turn.slotToElicit + ')' : '')},
      {label: t('Intent', 'インテント'), value: turn.intent + ' / ' + turn.state},
      {label: t('Slots', 'スロット'), value: turn.slots.map(s => s.name + '=' + s.value).join(', ') || '-'}]}/>}
  </SpaceBetween>;
}

export default function LexConversation({region, request, onPending}) {
  const {t} = useLocale();
  const [bots, setBots] = useState([]);
  const [error, setError] = useState('');
  const [bot, setBot] = useState('');
  useEffect(() => {
    const controller = new AbortController();
    allBots(request, region, controller.signal).then(rows => { setBots(rows); setError(''); }, e => { if (!controller.signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, [request, region]);
  const selected = bots.find(b => b.id === bot);
  return <Container header={<Header variant="h2">{t('Lex bot versions and test conversation', 'Lex ボットのバージョンと会話のテスト')}</Header>}>
    <SpaceBetween size="l">
      <Box>{t('Conversations run against the bot version an alias points to. The simulator matches the version\'s sample utterances word for word, elicits required slots with their prompts, and ends an intent as ReadyForFulfillment: no machine learning model or Lambda function runs.',
        '会話はエイリアスが指すボットバージョンに対して行われます。シミュレーターはバージョンのサンプル発話と単語ごとに一致させ、必須スロットをプロンプトで聞き取り、インテントを ReadyForFulfillment で終えます。機械学習モデルや Lambda 関数は動作しません。')}</Box>
      {error && <Alert type="error">{error}</Alert>}
      <FormField label={t('Bot', 'ボット')}>
        <Select selectedOption={selected ? {value: selected.id, label: selected.name + ' (' + selected.id + ')'} : null} placeholder={t('Choose a bot', 'ボットを選択')}
          options={bots.map(b => ({value: b.id, label: b.name + ' (' + b.id + ')'}))} onChange={e => setBot(e.detail.selectedOption.value)}/>
      </FormField>
      {bot && <BotDetail key={region + '/' + bot} bot={bot} region={region} request={request} onPending={onPending}/>}
    </SpaceBetween>
  </Container>;
}
