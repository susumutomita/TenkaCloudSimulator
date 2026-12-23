import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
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
import {useLocale} from './i18n.jsx';
import {SERVICE, canStart, detailResult, errorText, failureAnswer, listAll, listsResult, parseBody, paths, regionSession, selectReference, selectStore, sourceRows, startBody} from './omics-references.mjs';

const emptyForm = {roleArn: '', sourceFile: '', name: '', description: ''};

// Reference genome imports of one HealthOmics reference store. Stores are
// created in the catalog view; this panel imports FASTA files from the local
// S3 store and reads what was imported.
export default function OmicsReferences({region, request, onPending}) {
  const {t} = useLocale();
  const [stores, setStores] = useState([]);
  const [storesError, setStoresError] = useState(null);
  const [view, setView] = useState(selectStore(''));
  const [form, setForm] = useState(emptyForm);
  const [lastJob, setLastJob] = useState(null);
  const [notice, setNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const [listing, setListing] = useState(false);
  const active = useRef(null);
  const loads = useRef(null);
  if (!loads.current) loads.current = regionSession();
  const current = useRef(view);
  current.current = view;
  useEffect(() => () => { if (active.current) { active.current.abort(); active.current = null; onPending?.(false); } loads.current.end(); }, []);

  async function call(path, init, signal) {
    let response;
    try {
      response = await request(path, {...init, signal, headers: {...(init.headers || {}), 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    } catch (error) {
      return failureAnswer(error);
    }
    const text = await response.text();
    return {status: response.status, ok: response.ok, text, body: init.raw ? {} : parseBody(text)};
  }

  // run serializes writes; a failure is shown in the notice.
  async function run(task) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setNotice(null);
    try {
      await task(controller.signal);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') setNotice({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  // Each store load replaces the previous one; only the latest may update.
  async function loadStore(store) {
    const session = loads.current.begin(region + '/' + store);
    setView(selectStore(store));
    setLastJob(null);
    if (!store) return;
    setListing(true);
    const section = async (path, member) => {
      try {
        return {items: await listAll(request, region, session.controller.signal, path, member), error: null};
      } catch (error) {
        if (error?.name === 'AbortError') throw error;
        return {items: [], error: error.message};
      }
    };
    try {
      const references = await section(token => paths.references(store, token), 'references');
      const jobs = await section(token => paths.jobs(store, token), 'importJobs');
      if (loads.current.isCurrent(session)) setView(state => listsResult(state, store, references, jobs));
    } catch {
      // aborted by a newer load
    } finally {
      if (loads.current.isCurrent(session)) setListing(false);
    }
  }

  async function loadStores() {
    const session = loads.current.begin(region);
    setStores([]); setStoresError(null); setView(selectStore('')); setLastJob(null);
    setListing(true);
    try {
      const items = await listAll(request, region, session.controller.signal, paths.stores, 'referenceStores');
      if (loads.current.isCurrent(session)) setStores(items);
    } catch (error) {
      if (loads.current.isCurrent(session)) setStoresError(error.message);
    } finally {
      if (loads.current.isCurrent(session)) setListing(false);
    }
  }
  useEffect(() => { loadStores(); }, [region]);

  const store = view.store;
  const startImport = () => run(async signal => {
    const target = store;
    const started = await call(paths.start(target), {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(startBody(form))}, signal);
    if (!started.ok) throw Error(errorText(started.status, started.body));
    const job = await call(paths.job(target, started.body.id), {method: 'GET'}, signal);
    if (!job.ok) throw Error(errorText(job.status, job.body));
    if (current.current.store !== target) return;
    setLastJob(job.body);
    setNotice({type: started.body.status === 'FAILED' ? 'error' : 'success', message: t('Import job ', 'インポートジョブ ') + started.body.id + ': ' + started.body.status});
    await loadStore(target);
    setLastJob(job.body);
  });

  const showReference = reference => {
    setView(state => selectReference(state, reference));
    if (!reference) return;
    const target = store;
    run(async signal => {
      const meta = await call(paths.metadata(target, reference), {method: 'GET'}, signal);
      if (!meta.ok) { setView(state => detailResult(state, target, reference, null, errorText(meta.status, meta.body))); return; }
      const index = await call(paths.index(target, reference), {method: 'GET', raw: true}, signal);
      if (!index.ok) { setView(state => detailResult(state, target, reference, null, index.body.message || 'HTTP ' + index.status)); return; }
      setView(state => detailResult(state, target, reference, {...meta.body, index: index.text}, null));
    });
  };

  const deleteReference = () => run(async signal => {
    const target = store, reference = view.reference;
    const r = await call(paths.reference(target, reference), {method: 'DELETE'}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    setNotice({type: 'success', message: t('Reference deleted', 'リファレンスを削除しました')});
    await loadStore(target);
  });

  const off = busy || listing;
  const options = stores.map(s => ({value: s.id, label: (s.name ? s.name + ' ' : '') + '(' + s.id + ')'}));
  const detail = view.detail;
  return <Container header={<Header variant="h2" description={t('Import FASTA reference genomes from the local S3 store with an IAM role that trusts omics.amazonaws.com. Jobs finish in the request that starts them.', 'ローカル S3 ストアから、omics.amazonaws.com を信頼する IAM ロールで FASTA リファレンスゲノムをインポートします。ジョブは開始したリクエストの中で完了します。')}
    actions={<Button disabled={off} onClick={() => store ? loadStore(store) : loadStores()}>{t('Refresh', '更新')}</Button>}>{t('Reference genomes', 'リファレンスゲノム')}</Header>}>
    <SpaceBetween size="m">
      {notice && <Alert type={notice.type}>{notice.message}</Alert>}
      <FormField label={t('Reference store', 'リファレンスストア')} errorText={storesError}>
        <Select selectedOption={options.find(o => o.value === store) || null} disabled={off || !options.length} options={options}
          placeholder={options.length ? t('Choose a reference store', 'リファレンスストアを選択') : t('No reference store in this Region', 'このリージョンにリファレンスストアはありません')}
          onChange={({detail}) => loadStore(detail.selectedOption.value)}/>
      </FormField>
      {store && <>
        <SpaceBetween size="s">
          <FormField label={t('Import role ARN', 'インポートロール ARN')}><Input value={form.roleArn} disabled={off} onChange={({detail}) => setForm(f => ({...f, roleArn: detail.value}))}/></FormField>
          <FormField label={t('Source file (S3 URI)', 'ソースファイル (S3 URI)')}><Input value={form.sourceFile} disabled={off} placeholder="s3://bucket/genome.fa" onChange={({detail}) => setForm(f => ({...f, sourceFile: detail.value}))}/></FormField>
          <FormField label={t('Reference name', 'リファレンス名')}><Input value={form.name} disabled={off} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
          <FormField label={t('Description (optional)', '説明 (任意)')}><Input value={form.description} disabled={off} onChange={({detail}) => setForm(f => ({...f, description: detail.value}))}/></FormField>
          <Button variant="primary" disabled={off || !canStart(form)} onClick={startImport}>{t('Start import', 'インポートを開始')}</Button>
        </SpaceBetween>
        {lastJob && <Table items={sourceRows(lastJob)} trackBy="key" variant="embedded" ariaLabels={{tableLabel: t('Import job sources', 'インポートジョブのソース')}}
          header={<Header variant="h3">{t('Sources of job ', 'ジョブのソース ') + lastJob.id}</Header>}
          columnDefinitions={[{id: 'file', header: t('Source file', 'ソースファイル'), cell: r => r.file, minWidth: 200},
            {id: 'name', header: t('Name', '名前'), cell: r => r.name, minWidth: 120},
            {id: 'status', header: t('Status', '状態'), cell: r => r.status, minWidth: 100},
            {id: 'message', header: t('Message', 'メッセージ'), cell: r => r.message || r.referenceId, minWidth: 200}]}/>}
        {view.referencesError && <Alert type="error">{view.referencesError}</Alert>}
        <SelectableTable label={t('Reference selection', 'リファレンスの選択')} rowName={r => r.id} items={view.references} trackBy="id" variant="embedded" loading={listing}
          ariaLabels={{tableLabel: t('Imported references', 'インポート済みのリファレンス')}}
          selectedItems={view.references.filter(r => r.id === view.reference)} isItemDisabled={() => off}
          onSelectionChange={({detail}) => showReference(detail.selectedItems[0]?.id)}
          empty={<Box>{t('No references in this store', 'このストアにリファレンスはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + view.references.length + ')'}
            actions={<Button disabled={off || !view.reference} onClick={deleteReference}>{t('Delete reference', 'リファレンスを削除')}</Button>}>{t('References', 'リファレンス')}</Header>}
          columnDefinitions={[{id: 'id', header: 'ID', cell: r => r.id, minWidth: 120},
            {id: 'name', header: t('Name', '名前'), cell: r => r.name, minWidth: 140},
            {id: 'status', header: t('Status', '状態'), cell: r => r.status, minWidth: 90},
            {id: 'md5', header: 'MD5', cell: r => r.md5, minWidth: 260}]}/>
        {view.detailError && <Alert type="error">{view.detailError}</Alert>}
        {detail && <FormField label={t('FASTA index of ', 'FASTA インデックス: ') + detail.name}
          description={t('Source ', 'ソース ') + detail.files?.source?.contentLength + t(' bytes, index ', ' バイト、インデックス ') + detail.files?.index?.contentLength + t(' bytes', ' バイト')}>
          <Textarea value={detail.index} rows={6} readOnly/>
        </FormField>}
        {view.jobsError && <Alert type="error">{view.jobsError}</Alert>}
        <Table items={view.jobs} trackBy="id" variant="embedded" ariaLabels={{tableLabel: t('Import jobs', 'インポートジョブ')}}
          empty={<Box>{t('No import jobs', 'インポートジョブはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + view.jobs.length + ')'}>{t('Import jobs', 'インポートジョブ')}</Header>}
          columnDefinitions={[{id: 'id', header: 'ID', cell: r => r.id, minWidth: 120},
            {id: 'status', header: t('Status', '状態'), cell: r => r.status, minWidth: 200},
            {id: 'created', header: t('Created', '作成日時'), cell: r => r.creationTime, minWidth: 200}]}/>
      </>}
    </SpaceBetween>
  </Container>;
}
