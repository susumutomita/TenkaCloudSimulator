import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {CONTENT_TYPES, Controller, initialState, isoTime} from './qbusiness-documents.mjs';

const blankForm = {id: '', title: '', contentType: 'PLAIN_TEXT', text: '', uri: ''};

// QBusinessDocuments ingests inline text documents into a native index and
// retrieves source-backed passages through a native retriever.
export default function QBusinessDocuments({region, request, onPending}) {
  const {t} = useLocale();
  const [state, setState] = useState(initialState);
  const [form, setForm] = useState(blankForm);
  const [query, setQuery] = useState('');
  const controller = useRef(null);
  if (!controller.current) controller.current = new Controller(request, region, setState);
  const c = controller.current;
  useEffect(() => {
    c.loadApps();
    return () => c.dispose();
  }, []);
  useEffect(() => onPending?.(state.write.busy), [state.write.busy]);
  const option = (items, idKey, value) => {
    const item = items.find(i => i[idKey] === value);
    return item ? {value, label: item.displayName || value} : null;
  };
  const options = (items, idKey) => items.map(i => ({value: i[idKey], label: i.displayName || i[idKey], description: i[idKey]}));
  const errors = {documentId: t('Enter a document ID.', 'ドキュメント ID を入力してください。'),
    contentType: t('Choose a text content type.', 'テキストのコンテンツタイプを選択してください。'),
    uri: t('The source URI must start with http://, https://, ftp:// or file://.', 'ソース URI は http://、https://、ftp://、file:// で始めてください。')};
  const busy = state.write.busy;
  const nativeRetrievers = state.retrievers.items.filter(r => r.type === 'NATIVE_INDEX');
  return <Container header={<Header variant="h2" description={t('Inline text documents and passage retrieval', 'インラインのテキストドキュメントとパッセージ検索')}>
    {t('Amazon Q Business documents', 'Amazon Q Business ドキュメント')}</Header>}>
    <SpaceBetween size="l">
      <SpaceBetween size="s">
        <FormField label={t('Application', 'アプリケーション')} errorText={state.apps.error}>
          <Select disabled={busy} statusType={state.apps.loading ? 'loading' : 'finished'} placeholder={t('Choose an application', 'アプリケーションを選択')}
            selectedOption={option(state.apps.items, 'applicationId', state.appId)} options={options(state.apps.items, 'applicationId')}
            onChange={({detail}) => { setForm(blankForm); c.selectApp(detail.selectedOption.value); }}/>
        </FormField>
        <Button disabled={busy} onClick={() => c.loadApps()}>{t('Refresh applications', 'アプリケーションを再読み込み')}</Button>
      </SpaceBetween>
      {state.appId && <SpaceBetween size="m">
        <FormField label={t('Index', 'インデックス')} errorText={state.indexes.error}>
          <Select disabled={busy} statusType={state.indexes.loading ? 'loading' : 'finished'} placeholder={t('Choose an index', 'インデックスを選択')}
            selectedOption={option(state.indexes.items, 'indexId', state.indexId)} options={options(state.indexes.items, 'indexId')}
            onChange={({detail}) => c.selectIndex(detail.selectedOption.value)}/>
        </FormField>
        {state.indexId && <Table header={<Header variant="h3" counter={'(' + state.docs.items.length + ')'}>{t('Documents', 'ドキュメント')}</Header>}
          loading={state.docs.loading} loadingText={t('Loading documents', 'ドキュメントを読み込み中')} items={state.docs.items} trackBy="documentId"
          empty={<Box textAlign="center">{state.docs.error ? '' : t('No documents', 'ドキュメントはありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Document ID', 'ドキュメント ID'), cell: d => d.documentId, minWidth: 160},
            {id: 'status', header: t('Status', 'ステータス'), cell: d => d.status, minWidth: 110},
            {id: 'created', header: t('Created', '作成日時'), cell: d => isoTime(d.createdAt), minWidth: 200},
            {id: 'updated', header: t('Updated', '更新日時'), cell: d => isoTime(d.updatedAt), minWidth: 200},
            {id: 'delete', header: t('Actions', '操作'), cell: d => <Button variant="inline-link" disabled={busy}
              ariaLabel={t('Delete ', '削除 ') + d.documentId} onClick={() => c.deleteDocument(d.documentId, t('Document deleted', 'ドキュメントを削除しました'))}>{t('Delete', '削除')}</Button>, minWidth: 90},
          ]}
          footer={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy || state.docs.loading || state.docs.page === 0} onClick={() => c.loadDocuments(state.docs.page - 1)}>{t('Previous', '前へ')}</Button>
            <Box padding={{top: 'xxs'}}>{t('Page ', 'ページ ') + (state.docs.page + 1)}</Box>
            <Button disabled={busy || state.docs.loading || !state.docs.hasNext} onClick={() => c.loadDocuments(state.docs.page + 1)}>{t('Next', '次へ')}</Button>
          </SpaceBetween>}/>}
        {state.docs.error && <Alert type="error" header={t('Documents could not be listed', 'ドキュメントを一覧できませんでした')}>{state.docs.error}</Alert>}
        {state.indexId && <SpaceBetween size="s">
          <Header variant="h3">{t('Add or replace a document', 'ドキュメントを追加または置換')}</Header>
          <FormField label={t('Document ID', 'ドキュメント ID')}><Input disabled={busy} value={form.id} onChange={({detail}) => setForm({...form, id: detail.value})}/></FormField>
          <FormField label={t('Title', 'タイトル')} constraintText={t('Optional', '任意')}><Input disabled={busy} value={form.title} onChange={({detail}) => setForm({...form, title: detail.value})}/></FormField>
          <FormField label={t('Content type', 'コンテンツタイプ')}>
            <Select disabled={busy} selectedOption={{value: form.contentType, label: form.contentType}} options={CONTENT_TYPES.map(v => ({value: v, label: v}))}
              onChange={({detail}) => setForm({...form, contentType: detail.selectedOption.value})}/>
          </FormField>
          <FormField label={t('Text', 'テキスト')}><Textarea disabled={busy} rows={6} value={form.text} onChange={({detail}) => setForm({...form, text: detail.value})}/></FormField>
          <FormField label={t('Source URI', 'ソース URI')} constraintText={t('Optional. Stored as the _source_uri attribute and returned as the document URI.', '任意。_source_uri 属性として保存され、ドキュメント URI として返されます。')}>
            <Input disabled={busy} value={form.uri} onChange={({detail}) => setForm({...form, uri: detail.value})}/>
          </FormField>
          <Button variant="primary" disabled={busy} loading={busy} onClick={async () => {
            if (await c.putDocument(form, t('Document indexed', 'ドキュメントをインデックスに登録しました'))) setForm(blankForm);
          }}>{t('Put document', 'ドキュメントを登録')}</Button>
          {state.write.error && <Alert type="error" header={t('The document request failed', 'ドキュメントのリクエストに失敗しました')}>{errors[state.write.error] || state.write.error}</Alert>}
          {state.write.message && <Alert type="success">{state.write.message}</Alert>}
        </SpaceBetween>}
        <FormField label={t('Retriever', 'リトリーバー')} errorText={state.retrievers.error}
          constraintText={t('Only NATIVE_INDEX retrievers are searched.', 'NATIVE_INDEX リトリーバーのみ検索できます。')}>
          <Select disabled={busy} statusType={state.retrievers.loading ? 'loading' : 'finished'} placeholder={t('Choose a retriever', 'リトリーバーを選択')}
            selectedOption={option(nativeRetrievers, 'retrieverId', state.retrieverId)} options={options(nativeRetrievers, 'retrieverId')}
            onChange={({detail}) => c.selectRetriever(detail.selectedOption.value)}/>
        </FormField>
        {state.retrieverId && <SpaceBetween size="s">
          <FormField label={t('Query', 'クエリ')}><Input type="search" value={query} onChange={({detail}) => setQuery(detail.value)}/></FormField>
          <Button disabled={state.search.loading} onClick={() => c.search(query)}>{t('Search relevant content', '関連コンテンツを検索')}</Button>
          {state.search.error && <Alert type="error" header={t('The search failed', '検索に失敗しました')}>{state.search.error}</Alert>}
          <Table header={<Header variant="h3" counter={'(' + state.search.items.length + ')'}>{t('Relevant content', '関連コンテンツ')}</Header>}
            loading={state.search.loading} loadingText={t('Searching', '検索中')} items={state.search.items} trackBy="key"
            empty={<Box textAlign="center">{t('No passages', 'パッセージはありません')}</Box>} wrapLines
            columnDefinitions={[
              {id: 'content', header: t('Passage', 'パッセージ'), cell: r => r.content, minWidth: 280},
              {id: 'doc', header: t('Document', 'ドキュメント'), cell: r => r.title ? r.title + ' (' + r.documentId + ')' : r.documentId, minWidth: 160},
              {id: 'uri', header: t('Source', 'ソース'), cell: r => r.uri ? <Link external href={r.uri}>{r.uri}</Link> : '', minWidth: 200},
            ]}
            footer={<SpaceBetween direction="horizontal" size="xs">
              <Button disabled={state.search.loading || state.search.page === 0} onClick={() => c.search(state.search.query, state.search.page - 1)}>{t('Previous', '前へ')}</Button>
              <Box padding={{top: 'xxs'}}>{t('Page ', 'ページ ') + (state.search.page + 1)}</Box>
              <Button disabled={state.search.loading || !state.search.hasNext} onClick={() => c.search(state.search.query, state.search.page + 1)}>{t('Next', '次へ')}</Button>
            </SpaceBetween>}/>
        </SpaceBetween>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
