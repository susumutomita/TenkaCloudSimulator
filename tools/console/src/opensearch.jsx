import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {PAGE, documentPage, domainSummary, emptySchema, failureMessage, fieldSchema, indexFields, indexPath, searchBody, searchPath, validDomainName, validFieldName, validIndexName} from './opensearch.mjs';

// One request runs at a time and every control is disabled while it runs, so
// a response can never be shown under another domain or index. Each section
// keeps its own error, and a later success elsewhere does not clear it.
export default function OpenSearchIndexes({region, request}) {
  const {t} = useLocale();
  const [domainName, setDomainName] = useState('');
  const [domain, setDomain] = useState(null);
  const [domainError, setDomainError] = useState(null);
  const [indexName, setIndexName] = useState('');
  const [index, setIndex] = useState(null);
  const [indexError, setIndexError] = useState(null);
  const [notice, setNotice] = useState(null);
  const [field, setField] = useState('');
  const [keyword, setKeyword] = useState(false);
  const [docs, setDocs] = useState(null);
  const [docsError, setDocsError] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const send = async (method, path, body, signal) => {
    const response = await request(path, {method, signal, body,
      headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'es', 'X-Simulator-Region': region}});
    const text = await response.text();
    if (!response.ok) throw Error(failureMessage(response.status, text, response.headers?.get?.('X-Amzn-ErrorType') ?? ''));
    return text ? JSON.parse(text) : {};
  };
  async function run(fail, work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); fail(null);
    try { await work(controller.signal); }
    catch (error) { if (active.current === controller) fail(error.message); }
    finally { if (active.current === controller) {active.current = null; setBusy(false);} }
  }
  // Documents are a section of their own: a failed page keeps the index shown.
  async function page(target, name, from, signal) {
    setDocsError(null);
    try { setDocs(documentPage(await send('POST', searchPath(target.path, name), searchBody(from), signal), from)); }
    catch (error) { if (signal.aborted) throw error; setDocs(null); setDocsError(error.message); }
  }
  async function open(target, name, signal) {
    const fields = indexFields(await send('GET', indexPath(target.name, name), undefined, signal));
    setIndex({name, fields});
    if (target.path) await page(target, name, 0, signal); else setDocs(null);
  }
  const loadDomain = () => run(setDomainError, async signal => {
    setDomain(null); setIndex(null); setDocs(null); setIndexError(null); setDocsError(null); setNotice(null);
    const summary = domainSummary(await send('GET', '/2021-01-01/opensearch/domain/' + encodeURIComponent(domainName), undefined, signal));
    if (!summary) throw Error(t('The domain could not be read.', 'ドメインを読み取れませんでした。'));
    setDomain(summary);
  });
  // Index work goes to the loaded domain and the loaded index, not to whatever
  // the input fields hold now.
  const indexWork = work => { const target = domain; return run(setIndexError, signal => { setNotice(null); return work(target, signal); }); };
  const loadIndex = () => { const name = indexName; return indexWork(async (target, signal) => { setIndex(null); setDocs(null); setDocsError(null); await open(target, name, signal); }); };
  const createIndex = () => { const name = indexName; return indexWork(async (target, signal) => {
    await send('POST', indexPath(target.name), JSON.stringify({IndexName: name, IndexSchema: emptySchema()}), signal);
    setIndex(null); setDocs(null); setDocsError(null);
    await open(target, name, signal); setNotice(t('Index created.', 'インデックスを作成しました。'));
  }); };
  const addField = () => { const name = index.name, added = field, exact = keyword; return indexWork(async (target, signal) => {
    await send('PUT', indexPath(target.name, name), JSON.stringify({IndexSchema: fieldSchema(added, exact)}), signal);
    await open(target, name, signal); setNotice(t('Field added.', 'フィールドを追加しました。'));
  }); };
  const deleteIndex = () => { const name = index.name; return indexWork(async (target, signal) => {
    await send('DELETE', indexPath(target.name, name), undefined, signal);
    setIndex(null); setDocs(null); setDocsError(null); setNotice(t('Index deleted with its documents.', 'インデックスと文書を削除しました。'));
  }); };
  const turn = from => { const target = domain, name = index.name; return run(setDocsError, signal => page(target, name, from, signal)); };
  const fieldColumns = [
    {id: 'name', header: t('Field', 'フィールド'), cell: r => r.name, minWidth: 160},
    {id: 'type', header: t('Type', '種別'), cell: r => r.type, minWidth: 100},
  ];
  const docColumns = [
    {id: 'id', header: t('Document ID', '文書 ID'), cell: r => <span className="catalog-key">{r.id}</span>, minWidth: 160},
    {id: 'source', header: t('Source', 'ソース'), cell: r => <span className="catalog-key">{r.source}</span>, minWidth: 320},
  ];
  return <Container header={<Header variant="h2" description={t('Indexes of a domain and the documents stored through its endpoint. Documents are written with the OpenSearch REST API; this panel only lists them.', 'ドメインのインデックスと、エンドポイント経由で保存した文書です。文書の書き込みは OpenSearch REST API で行い、このパネルは一覧表示のみ行います。')}>{t('Indexes and documents', 'インデックスと文書')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Domain name', 'ドメイン名')}>
        <Input value={domainName} disabled={busy} onChange={e => setDomainName(e.detail.value)}/>
      </FormField>
      <Button disabled={busy || !validDomainName(domainName)} onClick={loadDomain}>{t('Load domain', 'ドメインを読み込む')}</Button>
      {domainError && <Alert type="error">{domainError}</Alert>}
      {domain && <SpaceBetween size="m">
        <Box>{t('Loaded domain', '読み込んだドメイン')}: <span className="catalog-key">{domain.name}</span>{domain.version ? ' (' + domain.version + ')' : ''}</Box>
        <Box>{domain.endpoint ? <span>{t('Endpoint', 'エンドポイント')}: <span className="catalog-key">{domain.endpoint}</span></span>
          : t('This domain reports no endpoint, so its documents cannot be listed.', 'このドメインはエンドポイントを返さないため、文書を一覧表示できません。')}</Box>
        <FormField label={t('Index name', 'インデックス名')} constraintText={t('Lowercase; not starting with _ or -; no spaces or , : " + / * \\ | ? # > <', '小文字。先頭に _ と - は不可。空白と , : " + / * \\ | ? # > < は不可')}>
          <Input value={indexName} disabled={busy} onChange={e => setIndexName(e.detail.value)}/>
        </FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Button disabled={busy || !validIndexName(indexName)} onClick={loadIndex}>{t('Load index', 'インデックスを読み込む')}</Button>
          <Button disabled={busy || !validIndexName(indexName)} onClick={createIndex}>{t('Create index', 'インデックスを作成')}</Button>
        </SpaceBetween>
        {indexError && <Alert type="error">{indexError}</Alert>}
        {notice && <Alert type="success">{notice}</Alert>}
        {index && <SpaceBetween size="m">
          <Box>{t('Loaded index', '読み込んだインデックス')}: <span className="catalog-key">{index.name}</span></Box>
          <Table variant="embedded" items={index.fields} trackBy="name" columnDefinitions={fieldColumns}
            empty={<Box textAlign="center">{t('No mapped fields', 'マッピングされたフィールドなし')}</Box>}/>
          <FormField label={t('New field', '新しいフィールド')} constraintText={t('1 to 64 letters, digits, _ and -, starting with a letter or digit', '1〜64 文字（英数字、_、-。先頭は英数字）')}>
            <Input value={field} disabled={busy} onChange={e => setField(e.detail.value)}/>
          </FormField>
          <Checkbox checked={keyword} disabled={busy} onChange={e => setKeyword(e.detail.checked)}>{t('Keyword field (exact values) instead of text', 'テキストではなくキーワード（完全一致）フィールドにする')}</Checkbox>
          <SpaceBetween direction="horizontal" size="s">
            <Button variant="primary" disabled={busy || !validFieldName(field)} onClick={addField}>{t('Add field', 'フィールドを追加')}</Button>
            <Button disabled={busy} onClick={deleteIndex}>{t('Delete index', 'インデックスを削除')}</Button>
          </SpaceBetween>
          {docsError && <Alert type="error">{docsError}</Alert>}
          {docs && <SpaceBetween size="s">
            <Box>{t('Documents', '文書')} ({docs.total}){docs.rows.length ? ': ' + (docs.from + 1) + '–' + (docs.from + docs.rows.length) : ''}</Box>
            <Table variant="embedded" items={docs.rows} trackBy="id" columnDefinitions={docColumns}
              empty={<Box textAlign="center">{t('No documents', '文書なし')}</Box>}/>
            <SpaceBetween direction="horizontal" size="s">
              <Button disabled={busy || !docs.previous} onClick={() => turn(docs.from - PAGE)}>{t('Previous', '前へ')}</Button>
              <Button disabled={busy || !docs.next} onClick={() => turn(docs.from + PAGE)}>{t('Next', '次へ')}</Button>
              <Button disabled={busy} onClick={() => turn(docs.from)}>{t('Refresh', '更新')}</Button>
            </SpaceBetween>
          </SpaceBetween>}
        </SpaceBetween>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
