import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SegmentedControl from '@cloudscape-design/components/segmented-control';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {documentInput,documentStatus,highlightParts,kendraCall,latestOnly,resultRows} from './kendra-documents.mjs';

const PAGE = 10;

function Highlighted({value}) {
  return <span>{highlightParts(value).map((part,i) => part.marked ? <strong key={i}>{part.text}</strong> : <span key={i}>{part.text}</span>)}</span>;
}

// KendraDocuments adds inline text documents to one index, searches them with
// Query or Retrieve, and checks or deletes a document by ID. Each section keeps
// its own error and its own request; the panel is keyed by Region and index,
// so another selection mounts a new panel and aborts this one's requests.
export default function KendraDocuments({request, region, indexId, busy, write, t}) {
  const controllers = useRef(new Set());
  useEffect(() => () => {for (const c of controllers.current) c.abort();}, []);
  const [docId,setDocId] = useState('');
  const [title,setTitle] = useState('');
  const [text,setText] = useState('');
  const [addError,setAddError] = useState('');
  const [added,setAdded] = useState('');
  const [query,setQuery] = useState('');
  const [mode,setMode] = useState('Query');
  const [search,setSearch] = useState(null);
  const [searchError,setSearchError] = useState('');
  const [searching,setSearching] = useState(false);
  const latest = useRef(latestOnly());
  const [lookup,setLookup] = useState('');
  const [status,setStatus] = useState('');
  const [statusError,setStatusError] = useState('');

  async function run(operation, input, onDone, onError, locked) {
    const release = locked ? write() : () => {};
    if (!release) return;
    const controller = new AbortController();
    controllers.current.add(controller);
    try {
      const output = await kendraCall(request,region,indexId,operation,input,controller.signal);
      if (!controller.signal.aborted) onDone(output);
    } catch (e) {
      if (!controller.signal.aborted) onError(e.message);
    } finally {
      controllers.current.delete(controller);
      release();
    }
  }

  function add() {
    setAddError(''); setAdded('');
    const id = docId.trim();
    run('BatchPutDocument', documentInput(id,title.trim(),text), () => {setAdded(id); setDocId(''); setTitle(''); setText('');}, setAddError, true);
  }

  function find(page) {
    const current = latest.current.begin();
    const retrieve = mode === 'Retrieve';
    setSearchError(''); setSearching(true);
    run(mode, {QueryText:query, PageNumber:page, PageSize:PAGE}, output => {
      if (!current()) return;
      setSearch({rows:resultRows(output,retrieve), page, retrieve, total:output.TotalNumberOfResults});
      setSearching(false);
    }, message => {
      if (!current()) return;
      setSearch(null); setSearchError(message); setSearching(false);
    }, false);
  }

  function check(operation) {
    const id = lookup.trim();
    setStatusError(''); setStatus('');
    if (operation === 'BatchGetDocumentStatus')
      run(operation, {DocumentInfoList:[{DocumentId:id}]}, output => setStatus(id+': '+documentStatus(output,id)), setStatusError, false);
    else
      run(operation, {DocumentIdList:[id]}, () => setStatus(t('Deleted ','削除しました: ')+id), setStatusError, true);
  }

  const more = search && (search.retrieve ? search.rows.length === PAGE : search.page*PAGE < (search.total ?? 0));
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Inline PLAIN_TEXT documents are stored in this index at once.','インラインの PLAIN_TEXT 文書をこのインデックスにすぐ保存します。')}>
      {t('Add a document','文書を追加')}</Header>}>
      <form onSubmit={e => {e.preventDefault(); add();}}>
        <SpaceBetween size="s">
          {addError && <Alert type="error">{addError}</Alert>}
          {added && <Alert type="success">{t('Indexed ','索引に追加しました: ')+added}</Alert>}
          <FormField label={t('Document ID','文書 ID')} controlId="kendra-doc-id"><Input value={docId} disabled={busy} onChange={e => setDocId(e.detail.value)}/></FormField>
          <FormField label={t('Document title','文書タイトル')} controlId="kendra-doc-title"><Input value={title} disabled={busy} onChange={e => setTitle(e.detail.value)}/></FormField>
          <FormField label={t('Document text','文書本文')} controlId="kendra-doc-text"><Textarea value={text} disabled={busy} onChange={e => setText(e.detail.value)}/></FormField>
          <Button formAction="submit" disabled={busy || !docId.trim() || !text.trim()}>{t('Add document','文書を追加')}</Button>
        </SpaceBetween>
      </form>
    </Container>
    <SpaceBetween size="s">
      <form onSubmit={e => {e.preventDefault(); find(1);}}>
        <SpaceBetween size="s">
          <SegmentedControl selectedId={mode} label={t('Search operation','検索操作')} onChange={e => setMode(e.detail.selectedId)}
            options={[{id:'Query',text:'Query'},{id:'Retrieve',text:'Retrieve'}]}/>
          <FormField label={t('Query text','検索テキスト')} controlId="kendra-query"><Input value={query} onChange={e => setQuery(e.detail.value)}/></FormField>
          <Button formAction="submit" disabled={!query.trim()}>{t('Search','検索')}</Button>
        </SpaceBetween>
      </form>
      {searchError && <Alert type="error">{searchError}</Alert>}
      <Table items={search?.rows ?? []} trackBy="id" loading={searching}
        header={<Header variant="h2" counter={search && !search.retrieve ? '('+(search.total ?? 0)+')' : undefined}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={searching || !search || search.page <= 1} onClick={() => find(search.page-1)}>{t('Previous page','前のページ')}</Button>
            <Button disabled={searching || !more} onClick={() => find(search.page+1)}>{t('Next page','次のページ')}</Button>
          </SpaceBetween>}>{t('Search results','検索結果')}</Header>}
        empty={<Box>{search ? t('No document matches.','一致する文書はありません。') : t('Run a search to see results.','検索すると結果を表示します。')}</Box>}
        columnDefinitions={[
          {id:'doc',header:t('Document ID','文書 ID'),minWidth:140,cell:row => row.documentId},
          {id:'title',header:t('Title','タイトル'),minWidth:140,cell:row => row.title},
          {id:'excerpt',header:t('Excerpt','抜粋'),minWidth:280,cell:row => <Highlighted value={row.excerpt}/>},
        ]}/>
    </SpaceBetween>
    <Container header={<Header variant="h2">{t('Document status','文書の状態')}</Header>}>
      <SpaceBetween size="s">
        {statusError && <Alert type="error">{statusError}</Alert>}
        {status && <Box>{status}</Box>}
        <FormField label={t('Document ID to check','確認する文書 ID')} controlId="kendra-status-id"><Input value={lookup} onChange={e => setLookup(e.detail.value)}/></FormField>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={!lookup.trim()} onClick={() => check('BatchGetDocumentStatus')}>{t('Check status','状態を確認')}</Button>
          <Button disabled={busy || !lookup.trim()} onClick={() => check('BatchDeleteDocument')}>{t('Delete document','文書を削除')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
