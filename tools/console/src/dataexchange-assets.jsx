import React, {useCallback, useEffect, useRef, useState} from 'react';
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
import {dataExchangeCall, exportJob, importJob, listAssets, listDataSets, listJobs, listRevisions, runJob} from './dataexchange-assets.mjs';
import {useLocale} from './i18n.jsx';

// Assets and S3 jobs of one revision, read through ListRevisionAssets and ListJobs.
export default function DataExchangeAssets({region, request, onPending}) {
  const {t} = useLocale();
  const [dataSets, setDataSets] = useState([]);
  const [revisions, setRevisions] = useState([]);
  const [dataSet, setDataSet] = useState('');
  const [revision, setRevision] = useState('');
  const [assets, setAssets] = useState([]);
  const [jobs, setJobs] = useState([]);
  const [bucket, setBucket] = useState('');
  const [key, setKey] = useState('');
  const [name, setName] = useState('');
  const [selected, setSelected] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const [tick, setTick] = useState(0);
  const active = useRef(null);
  const loaders = useRef({});
  const ids = {dataSet, revision};
  const refresh = () => setTick(value => value + 1);
  useEffect(() => () => {active.current?.abort(); Object.values(loaders.current).forEach(controller => controller.abort());}, []);
  // Reads are not gated by a pending write. The data sets, the revisions and a
  // revision's assets and jobs each have their own cancellation scope: a newer
  // read of the same scope replaces the one in flight, and scopes never cancel
  // each other.
  const stop = useCallback(scope => { loaders.current[scope]?.abort(); delete loaders.current[scope]; }, []);
  const load = useCallback(async (scope, work) => {
    stop(scope);
    const controller = new AbortController();
    loaders.current[scope] = controller;
    try { await work(controller.signal); }
    catch (error) { if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message}); }
  }, [stop]);
  const guard = useCallback(async work => {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try { return await work(controller.signal); }
    catch (error) { if (active.current === controller) setFeedback({type: 'error', message: error.message}); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending(false); } }
  }, [onPending]);
  useEffect(() => { load('dataSets', async signal => setDataSets(await listDataSets(request, region, signal))); }, [request, region, tick]);
  useEffect(() => {
    setRevisions([]); setRevision(''); setAssets([]); setJobs([]);
    if (dataSet) load('revisions', async signal => setRevisions(await listRevisions(request, region, dataSet, signal)));
  }, [dataSet]);
  useEffect(() => {
    setAssets([]); setJobs([]); setSelected([]);
    // Without a revision, the assets of the previous one are no longer wanted.
    stop('assets');
    if (dataSet && revision) load('assets', async signal => {
      setAssets(await listAssets(request, region, ids, signal));
      setJobs(await listJobs(request, region, ids, signal));
    });
  }, [dataSet, revision, tick]);
  const chosen = revisions.find(item => item.id === revision);
  const run = (body, label) => guard(async signal => {
    const job = await runJob(request, region, body, signal);
    setFeedback(job.state === 'COMPLETED' ? {type: 'success', message: label + ': ' + job.state}
      : {type: 'error', message: label + ': ' + job.state + (job.errors.length ? ' - ' + job.errors.join('; ') : '')});
    return true;
  }).then(done => { if (done) refresh(); });
  const change = (method, path, body, message) => guard(async signal => {
    await dataExchangeCall(request, region, method, path, null, body, signal);
    setFeedback({type: 'success', message});
    return true;
  }).then(done => { if (done) refresh(); });
  const base = '/v1/data-sets/' + dataSet + '/revisions/' + revision + '/assets/';
  const asset = selected[0];
  return <Container header={<Header variant="h2" description={t('Assets copy bytes between local S3 objects and a revision. A job finishes when it is started.',
      'アセットはローカル S3 オブジェクトとリビジョンの間でバイトをコピーします。ジョブは開始時に完了します。')}>
      {t('Data Exchange assets', 'Data Exchange アセット')}</Header>}>
    <SpaceBetween size="m">
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Data set', 'データセット')}><Select disabled={busy} selectedOption={dataSet ? {value: dataSet, label: dataSets.find(d => d.id === dataSet)?.name || dataSet} : null}
          placeholder={t('Choose a data set', 'データセットを選択')} options={dataSets.map(d => ({value: d.id, label: d.name, description: d.assetType}))}
          onChange={({detail}) => { if (detail.selectedOption.value !== dataSet) { setDataSet(detail.selectedOption.value); setRevision(''); } }}/></FormField>
        <FormField label={t('Revision', 'リビジョン')}><Select disabled={busy || !dataSet} selectedOption={revision ? {value: revision, label: revision} : null}
          placeholder={t('Choose a revision', 'リビジョンを選択')} options={revisions.map(r => ({value: r.id, label: r.id, description: r.finalized ? t('Finalized', '確定済み') : t('Open', '未確定')}))}
          onChange={({detail}) => setRevision(detail.selectedOption.value)}/></FormField>
        <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={busy} onClick={refresh}/>
      </SpaceBetween>
      {revision && <SpaceBetween size="s">
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('S3 bucket', 'S3 バケット')}><Input value={bucket} onChange={({detail}) => setBucket(detail.value)} disabled={busy}/></FormField>
          <FormField label={t('S3 object key', 'S3 オブジェクトキー')} constraintText={t('Optional for export: the asset name is used', 'エクスポートでは任意（アセット名を使用）')}>
            <Input value={key} onChange={({detail}) => setKey(detail.value)} disabled={busy}/></FormField>
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={busy || !bucket || !key || chosen?.finalized} onClick={() => run(importJob(ids, bucket, key), t('Import', 'インポート'))}>{t('Import from S3', 'S3 からインポート')}</Button>
          <Button disabled={busy || !bucket || !asset} onClick={() => run(exportJob(ids, asset.id, bucket, key), t('Export', 'エクスポート'))}>{t('Export selected asset', '選択したアセットをエクスポート')}</Button>
        </SpaceBetween>
        <SelectableTable label={t('Select an asset', 'アセットを選択')} rowName={item => item.name}
          items={assets} trackBy="id" wrapLines selectedItems={selected} onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
          ariaLabels={{tableLabel: t('Assets', 'アセット')}}
          empty={<Box textAlign="center" color="inherit">{t('This revision has no assets.', 'このリビジョンにアセットはありません。')}</Box>}
          header={<Header variant="h3" counter={'(' + assets.length + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
            <Input value={name} onChange={({detail}) => setName(detail.value)} placeholder={t('New asset name', '新しいアセット名')} ariaLabel={t('New asset name', '新しいアセット名')} disabled={busy}/>
            <Button disabled={busy || !asset || !name || chosen?.finalized} onClick={() => change('PATCH', base + asset.id, {Name: name}, t('Asset renamed', 'アセット名を変更しました'))}>{t('Rename', '名前を変更')}</Button>
            <Button disabled={busy || !asset || chosen?.finalized} onClick={() => change('DELETE', base + asset.id, null, t('Asset deleted', 'アセットを削除しました'))}>{t('Delete', '削除')}</Button>
          </SpaceBetween>}>{t('Assets', 'アセット')}</Header>}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 220, cell: a => a.name, isRowHeader: true},
            {id: 'size', header: t('Size (bytes)', 'サイズ（バイト）'), minWidth: 140, cell: a => a.size},
            {id: 'id', header: t('Asset ID', 'アセット ID'), minWidth: 240, cell: a => <span className="catalog-key">{a.id}</span>}]}/>
        <Table items={jobs} trackBy="id" wrapLines
          ariaLabels={{tableLabel: t('Jobs', 'ジョブ')}}
          empty={<Box textAlign="center" color="inherit">{t('This revision has no jobs.', 'このリビジョンにジョブはありません。')}</Box>}
          header={<Header variant="h3" counter={'(' + jobs.length + ')'}>{t('Jobs', 'ジョブ')}</Header>}
          columnDefinitions={[{id: 'type', header: t('Type', '種類'), minWidth: 220, cell: j => j.type, isRowHeader: true},
            {id: 'state', header: t('State', '状態'), minWidth: 130, cell: j => j.state},
            {id: 'errors', header: t('Errors', 'エラー'), minWidth: 260, cell: j => j.errors.join('; ') || '-'},
            {id: 'actions', header: t('Actions', '操作'), minWidth: 220, cell: j => j.state === 'WAITING' ? <SpaceBetween direction="horizontal" size="xs">
              <Button disabled={busy} onClick={() => change('PATCH', '/v1/jobs/' + j.id, null, t('Job started', 'ジョブを開始しました'))}>{t('Start', '開始')}</Button>
              <Button disabled={busy} onClick={() => change('DELETE', '/v1/jobs/' + j.id, null, t('Job cancelled', 'ジョブをキャンセルしました'))}>{t('Cancel', 'キャンセル')}</Button></SpaceBetween> : '-'}]}/>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
