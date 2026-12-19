import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {listJobs, readInventory, readVault, startInventoryJob} from './glacier-jobs.mjs';

// Jobs of one Glacier vault: the list from ListJobs, a button that starts an
// inventory-retrieval job, and the JSON inventory of a job that succeeded.
export default function GlacierJobs({request, region, name, arn, busy, write, onVault, t}) {
  const [jobs, setJobs] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [started, setStarted] = useState('');
  const [revision, setRevision] = useState(0);
  const [inventory, setInventory] = useState(null);
  const [reading, setReading] = useState('');
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listJobs(request, region, {name, arn}, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setJobs(rows);})
      .catch(e => {if (!controller.signal.aborted) {setJobs([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, name, arn, revision]);

  async function start() {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setError(''); setStarted('');
    try {
      const vault = {name, arn};
      const job = await startInventoryJob(request, region, vault, controller.signal);
      // The inventory is taken when the job starts, so the vault totals may have changed.
      const latest = await readVault(request, region, vault, controller.signal);
      if (!controller.signal.aborted) {setStarted(job); onVault(latest);}
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      if (pending.current === controller) pending.current = null;
      release();
      // List again in every case: a job may exist even when the readback failed.
      if (!controller.signal.aborted) setRevision(value => value + 1);
    }
  }

  async function show(job) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setError(''); setReading(job); setInventory(null);
    try {
      const result = await readInventory(request, region, {name, arn}, job, controller.signal);
      if (!controller.signal.aborted) setInventory({job, ...result});
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      if (pending.current === controller) pending.current = null;
      if (!controller.signal.aborted) setReading('');
    }
  }

  const disabled = loading || busy || !!reading;
  const state = job => job.status === 'Succeeded' ? <StatusIndicator type="success">{t('Succeeded', '成功')}</StatusIndicator>
    : job.status === 'InProgress' ? <StatusIndicator type="in-progress">{t('In progress', '進行中')}</StatusIndicator>
    : <StatusIndicator type="error">{t('Failed', '失敗')}</StatusIndicator>;
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    {started && <Alert type="success" dismissible onDismiss={() => setStarted('')}
      dismissAriaLabel={t('Dismiss', '閉じる')}>
      {t('Started inventory job ', 'インベントリジョブを開始しました: ')}<span className="catalog-key">{started}</span></Alert>}
    <Table items={jobs} trackBy="id" wrapLines loading={loading} loadingText={t('Loading jobs', 'ジョブを読み込み中')}
      ariaLabels={{tableLabel: t('Retrieval jobs', '取り出しジョブ')}}
      empty={<Box textAlign="center" color="inherit">{t('This vault has no jobs.', 'このボールトにジョブはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + jobs.length + ')'}
        description={t('From ListJobs. A local job completes a few seconds after it starts, and its output is held for 24 hours. Refresh to update the status.',
          'ListJobs の結果です。ローカルのジョブは開始から数秒で完了し、出力は 24 時間保持されます。状態は更新ボタンで読み直します。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" disabled={disabled} ariaLabel={t('Refresh jobs', 'ジョブを更新')}
            onClick={() => setRevision(value => value + 1)}/>
          <Button disabled={disabled} onClick={start}>{t('Start inventory job', 'インベントリジョブを開始')}</Button>
        </SpaceBetween>}>{t('Retrieval jobs', '取り出しジョブ')}</Header>}
      columnDefinitions={[
        {id: 'id', header: t('Job ID', 'ジョブ ID'), minWidth: 240, cell: job => <span className="catalog-key">{job.id}</span>, isRowHeader: true},
        {id: 'type', header: t('Type', '種類'), minWidth: 170, cell: job => job.inventory ? t('Inventory retrieval', 'インベントリの取得') : t('Archive retrieval', 'アーカイブの取り出し')},
        {id: 'status', header: t('Status', 'ステータス'), minWidth: 140, cell: state},
        {id: 'created', header: t('Started', '開始日時'), cell: job => job.created},
        {id: 'completed', header: t('Completed', '完了日時'), cell: job => job.completed || '-'},
        {id: 'output', header: t('Output', '出力'), minWidth: 200, cell: job => job.inventoryReady
          ? <Button disabled={disabled} loading={reading === job.id} ariaLabel={t('Show inventory of job ', '次のジョブのインベントリを表示: ') + job.id}
            onClick={() => show(job.id)}>{t('Show inventory', 'インベントリを表示')}</Button>
          : job.status === 'Succeeded' ? t('Download with GetJobOutput', 'GetJobOutput でダウンロード') : '-'},
      ]}/>
    {inventory && <Table items={inventory.archives} trackBy="id" variant="container" wrapLines
      ariaLabels={{tableLabel: t('Vault inventory', 'ボールトのインベントリ')}}
      empty={<Box textAlign="center" color="inherit">{t('This inventory lists no archives.', 'このインベントリにアーカイブはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + inventory.archives.length + ')'}
        description={<>{t('Output of job ', '次のジョブの出力: ')}<span className="catalog-key">{inventory.job}</span>{'. '}
          {t('Inventory date ', 'インベントリ日時 ')}{inventory.date}{'. '}
          {inventory.bytes + ' ' + t('bytes in total.', 'バイト（合計）')}</>}>{t('Vault inventory', 'ボールトのインベントリ')}</Header>}
      columnDefinitions={[
        {id: 'id', header: t('Archive ID', 'アーカイブ ID'), minWidth: 240, cell: archive => <span className="catalog-key">{archive.id}</span>, isRowHeader: true},
        {id: 'description', header: t('Description', '説明'), minWidth: 160, cell: archive => archive.description || '-'},
        {id: 'created', header: t('Created', '作成日時'), cell: archive => archive.created},
        {id: 'size', header: t('Size (bytes)', 'サイズ（バイト）'), cell: archive => archive.size},
        {id: 'hash', header: t('SHA-256 tree hash', 'SHA-256 ツリーハッシュ'), minWidth: 240, cell: archive => <span className="catalog-key">{archive.hash}</span>},
      ]}/>}
  </SpaceBetween>;
}
