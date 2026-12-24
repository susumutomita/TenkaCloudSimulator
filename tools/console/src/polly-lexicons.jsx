import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import TextFilter from '@cloudscape-design/components/text-filter';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {POLLY_MAX_CONTENT, filterVoices, lexiconCanSave, lexiconContentLength, lexiconError, lexiconPath, lexiconRow, lexiconRows, voiceRows} from './polly-lexicons.mjs';

export default function PollyLexicons({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [name, setName] = useState('');
  const [content, setContent] = useState('');
  const [selected, setSelected] = useState(null);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  // null until the Region's list has been read.
  const [voices, setVoices] = useState(null);
  const [voicesError, setVoicesError] = useState('');
  const [filter, setFilter] = useState('');
  const [page, setPage] = useState(1);
  const active = useRef(null);
  useEffect(() => {let open = true; refresh().then(() => open && loadVoices()); return () => {open = false; if (active.current) {active.current.abort(); active.current = null; onPending(false);}};}, []);
  // A failure is reported beside the table or form that asked.
  async function send(method, path, body, report = showLexiconError) {
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); report('');
    try {
      const response = await request(path, {method, signal: controller.signal,
        headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'polly', 'X-Simulator-Region': region},
        body: body === undefined ? undefined : JSON.stringify(body)});
      const text = await response.text();
      const result = text ? JSON.parse(text) : {};
      if (!response.ok) throw Error(lexiconError(result, response.status));
      return active.current === controller ? result : null;
    } catch (error) {
      if (active.current === controller) report(error.message);
      return null;
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  function showLexiconError(message) {
    setFeedback(message ? {type: 'error', message} : null);
  }
  // The prefix says that a write succeeded when only the list after it failed.
  async function refresh(prefix = '') {
    const result = await send('GET', '/v1/lexicons', undefined, message => showLexiconError(message && prefix + message));
    if (result) setRows(lexiconRows(result));
    return result !== null;
  }
  async function loadVoices() {
    const result = await send('GET', '/v1/voices', undefined, setVoicesError);
    if (result) setVoices(voiceRows(result));
  }
  async function load(item) {
    const result = await send('GET', lexiconPath(item.name));
    if (!result) return;
    setSelected(lexiconRow(result)); setName(result.Lexicon.Name); setContent(result.Lexicon.Content);
  }
  async function save() {
    if (await send('PUT', lexiconPath(name), {Content: content}) === null) return;
    if (await refresh(t('Lexicon saved, but the list could not be read. ', 'レキシコンを保存しましたが、一覧を読み込めませんでした。'))) setFeedback({type: 'success', message: t('Lexicon saved', 'レキシコンを保存しました')});
  }
  async function remove() {
    if (await send('DELETE', lexiconPath(selected.name)) === null) return;
    setSelected(null); setName(''); setContent('');
    if (await refresh(t('Lexicon deleted, but the list could not be read. ', 'レキシコンを削除しましたが、一覧を読み込めませんでした。'))) setFeedback({type: 'success', message: t('Lexicon deleted', 'レキシコンを削除しました')});
  }
  const length = lexiconContentLength(content);
  const genderLabel = gender => gender === 'Female' ? t('Female', '女性') : t('Male', '男性');
  const found = filterVoices(voices || [], filter, genderLabel);
  return <SpaceBetween size="m">
    <Alert type="info">{t('Speech synthesis is not available: the simulator has no speech engine, so no listed voice can speak, synthesis tasks are refused and stored lexicons are never applied.',
      '音声合成は利用できません。シミュレーターには音声エンジンがないため、一覧の音声は発話できず、合成タスクは拒否され、保存したレキシコンは適用されません。')}</Alert>
    <Container header={<Header variant="h2" actions={<Button disabled={busy} onClick={() => refresh()}>{t('Refresh', '更新')}</Button>}>{t('Pronunciation lexicons', '発音レキシコン')}</Header>}>
      <SelectableTable label={t('Select a lexicon', 'レキシコンを選択')} rowName={row => t('Select ', '選択: ') + row.name}
        items={rows} trackBy="name" variant="embedded" loading={busy}
        ariaLabels={{tableLabel: t('Pronunciation lexicons', '発音レキシコン')}}
        selectedItems={selected ? rows.filter(row => row.name === selected.name) : []}
        onSelectionChange={({detail}) => detail.selectedItems[0] && !busy && load(detail.selectedItems[0])}
        empty={<Box textAlign="center">{t('No lexicons in this Region', 'このリージョンにレキシコンはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: row => row.name, minWidth: 120},
          {id: 'alphabet', header: t('Alphabet', '音素表記'), cell: row => row.alphabet, minWidth: 100},
          {id: 'language', header: t('Language', '言語'), cell: row => row.language, minWidth: 100},
          {id: 'lexemes', header: t('Lexemes', 'レキセム数'), cell: row => row.lexemes, minWidth: 100},
          {id: 'size', header: t('Size (characters)', 'サイズ (文字)'), cell: row => row.size, minWidth: 140},
          {id: 'modified', header: t('Last modified', '最終更新'), cell: row => row.modified && <time dateTime={row.modified}>{row.modified}</time>, minWidth: 220}]}/>
    </Container>
    <Container header={<Header variant="h2">{t('Store a lexicon', 'レキシコンを保存')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Lexicon name', 'レキシコン名')} constraintText={t('1 to 20 letters or digits. An existing name is replaced.', '英数字 1〜20 文字。既存の名前は置き換えられます。')}>
          <Input value={name} disabled={busy} onChange={({detail}) => setName(detail.value)}/></FormField>
        <FormField label={t('PLS content', 'PLS の内容')} constraintText={length + ' / ' + POLLY_MAX_CONTENT + ' ' + t('characters', '文字')}>
          <Textarea value={content} disabled={busy} rows={10} onChange={({detail}) => setContent(detail.value)}/></FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={busy || !lexiconCanSave(name, content)} onClick={save}>{t('Save lexicon', 'レキシコンを保存')}</Button>
          <Button disabled={busy || !selected} onClick={remove}>{t('Delete lexicon', 'レキシコンを削除')}</Button>
        </SpaceBetween>
        {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" counter={voices ? '(' + voices.length + ')' : undefined} description={t('Published voices and the engines this Region offers for them.', '公開されている音声と、このリージョンで使えるエンジンです。')}
      actions={<Button disabled={busy} ariaLabel={t('Refresh voices', '音声の一覧を更新')} onClick={loadVoices}>{t('Refresh', '更新')}</Button>}>{t('Voices', '音声')}</Header>}>
      {voicesError && <Alert type="error">{voicesError}</Alert>}
      <Table items={found.slice((page - 1) * 10, page * 10)} trackBy="id" variant="embedded" loading={busy && !voices} loadingText={t('Loading voices', '音声を読み込み中')}
        ariaLabels={{tableLabel: t('Voices', '音声')}}
        filter={<TextFilter filteringText={filter} filteringPlaceholder={t('Find voices', '音声を検索')} filteringAriaLabel={t('Filter voices', '音声を絞り込む')}
          countText={filter ? found.length + t(found.length === 1 ? ' match' : ' matches', ' 件一致') : ''}
          onChange={({detail}) => {setFilter(detail.filteringText); setPage(1);}}/>}
        pagination={<Pagination currentPageIndex={page} pagesCount={Math.max(1, Math.ceil(found.length / 10))} onChange={({detail}) => setPage(detail.currentPageIndex)}
          ariaLabels={{paginationLabel: t('Voice pages', '音声のページ'), nextPageLabel: t('Next page', '次のページ'), previousPageLabel: t('Previous page', '前のページ'), pageLabel: n => t('Page ', 'ページ ') + n}}/>}
        empty={<Box textAlign="center">{voices ? t('No voices match your filter.', '検索条件に一致する音声がありません。') : t('Voices have not been read. Choose Refresh.', '音声を読み込んでいません。「更新」を押してください。')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: row => row.name, minWidth: 110},
          {id: 'id', header: t('Voice ID', '音声 ID'), cell: row => row.id, minWidth: 110},
          {id: 'gender', header: t('Gender', '性別'), cell: row => genderLabel(row.gender), minWidth: 90},
          {id: 'language', header: t('Language', '言語'), cell: row => row.language, minWidth: 200},
          {id: 'also', header: t('Additional languages', '追加の言語'), cell: row => row.also || '-', minWidth: 160},
          {id: 'engines', header: t('Engines', 'エンジン'), cell: row => row.engines, minWidth: 220}]}/>
    </Container>
  </SpaceBetween>;
}
