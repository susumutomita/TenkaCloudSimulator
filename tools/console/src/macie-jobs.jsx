import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Multiselect from '@cloudscape-design/components/multiselect';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {createJob, findingRow, jobFindings, jobInput, listBuckets, listIdentifiers, listJobs, sectionLoader, validJobName} from './macie-jobs.mjs';

const empty = {items: null, error: null, key: null};

// Classification jobs, the findings of the selected job and the bucket
// inventory. Every section loads, fails and reloads on its own.
export default function MacieJobs({region, request, t}) {
  const [jobs, setJobs] = useState(empty);
  const [buckets, setBuckets] = useState(empty);
  const [identifiers, setIdentifiers] = useState(empty);
  const [findings, setFindings] = useState({...empty, items: []});
  const [name, setName] = useState('');
  const [chosenBuckets, setChosenBuckets] = useState([]);
  const [chosenIdentifiers, setChosenIdentifiers] = useState([]);
  const [creating, setCreating] = useState(false);
  const [created, setCreated] = useState(null);
  const [createError, setCreateError] = useState(null);
  const write = useRef(null);
  const load = useMemo(() => ({
    jobs: sectionLoader(signal => listJobs(request, region, signal), setJobs),
    buckets: sectionLoader(signal => listBuckets(request, region, signal), setBuckets),
    identifiers: sectionLoader(signal => listIdentifiers(request, region, signal), setIdentifiers),
    findings: sectionLoader((signal, job) => job ? jobFindings(request, region, job, signal) : [], setFindings),
  }), [request, region]);
  useEffect(() => {
    load.jobs(); load.buckets(); load.identifiers();
    return () => {Object.values(load).forEach(section => section.stop()); write.current?.abort();};
  }, [load]);
  const selected = jobs.items?.find(job => job.jobId === findings.key);
  const account = buckets.items?.[0]?.accountId;
  const ready = validJobName(name) && chosenBuckets.length > 0 && chosenIdentifiers.length > 0 && chosenIdentifiers.length <= 30 && account;
  const submit = async event => {
    event.preventDefault();
    if (write.current || !ready) return;
    const controller = write.current = new AbortController();
    setCreating(true); setCreated(null); setCreateError(null);
    try {
      const input = jobInput(name, account, chosenBuckets.map(o => o.value), chosenIdentifiers.map(o => o.value), crypto.randomUUID());
      const job = await createJob(request, region, input, controller.signal);
      if (write.current !== controller) return;
      setCreated(job.jobId); setName('');
      load.jobs(); load.buckets(); load.findings(job.jobId);
    } catch (error) {
      if (write.current === controller) setCreateError(error.message);
    } finally {
      if (write.current === controller) {write.current = null; setCreating(false);}
    }
  };
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={jobs.items ? '(' + jobs.items.length + ')' : undefined}
      actions={<Button iconName="refresh" ariaLabel={t('Reload jobs', 'ジョブを再読み込み')} onClick={() => load.jobs()}/>}
      description={t('A one-time job runs while it is created and is COMPLETE at once. It reads local S3 objects with custom data identifiers only.', '1 回限りのジョブは作成時に実行され、すぐに COMPLETE になります。ローカルの S3 オブジェクトをカスタムデータ識別子だけで検査します。')}>
      {t('Classification jobs', '分類ジョブ')}</Header>}>
      <SpaceBetween size="m">
        {jobs.error && <Alert type="error" header={t('Jobs could not be loaded', 'ジョブを読み込めませんでした')}>{jobs.error}</Alert>}
        <SelectableTable label={t('Classification jobs', '分類ジョブ')} rowName={job => job.name + ' ' + job.jobId}
          items={jobs.items || []} loading={jobs.items === null} trackBy="jobId" variant="embedded"
          selectedItems={selected ? [selected] : []} onSelectionChange={e => load.findings(e.detail.selectedItems[0]?.jobId)}
          empty={t('No classification jobs', '分類ジョブはありません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: job => job.name},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: job => job.jobStatus},
            {id: 'buckets', header: t('Buckets', 'バケット'), minWidth: 180, cell: job => (job.bucketDefinitions || []).flatMap(d => d.buckets || []).join(', ')},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: job => job.createdAt},
            {id: 'id', header: t('Job ID', 'ジョブ ID'), minWidth: 280, cell: job => job.jobId}]}/>
      </SpaceBetween>
    </Container>
    {findings.key && <Container header={<Header variant="h2" counter={findings.items ? '(' + findings.items.length + ')' : undefined}>
      {t('Findings of job ', 'ジョブの検出結果: ')}{selected?.name ?? findings.key}</Header>}>
      <SpaceBetween size="m">
        {findings.error && <Alert type="error" header={t('Findings could not be loaded', '検出結果を読み込めませんでした')}>{findings.error}</Alert>}
        <Table items={(findings.items || []).map(findingRow)} loading={findings.items === null} trackBy="id" variant="embedded"
          empty={t('This job stored no finding that is still retained', 'このジョブには保持中の検出結果がありません')}
          columnDefinitions={[{id: 'object', header: t('Object', 'オブジェクト'), minWidth: 220, cell: row => row.object},
            {id: 'severity', header: t('Severity', '重要度'), minWidth: 110, cell: row => row.severity},
            {id: 'count', header: t('Occurrences', '検出数'), minWidth: 120, cell: row => row.occurrences},
            {id: 'identifiers', header: t('Custom data identifiers', 'カスタムデータ識別子'), minWidth: 220, cell: row => row.identifiers},
            {id: 'lines', header: t('Lines', '行'), minWidth: 120, cell: row => row.lines}]}/>
      </SpaceBetween>
    </Container>}
    <Container header={<Header variant="h2" counter={buckets.items ? '(' + buckets.items.length + ')' : undefined}
      actions={<Button iconName="refresh" ariaLabel={t('Reload buckets', 'バケットを再読み込み')} onClick={() => load.buckets()}/>}
      description={t('Local S3 buckets of this Region. Classifiable objects end in .htm, .html, .txt, .xml, .yaml or .yml.', 'このリージョンのローカル S3 バケットです。分類できるのは .htm、.html、.txt、.xml、.yaml、.yml で終わるオブジェクトです。')}>
      {t('S3 buckets', 'S3 バケット')}</Header>}>
      <SpaceBetween size="m">
        {buckets.error && <Alert type="error" header={t('Buckets could not be loaded', 'バケットを読み込めませんでした')}>{buckets.error}</Alert>}
        <Table items={buckets.items || []} loading={buckets.items === null} trackBy="bucketName" variant="embedded"
          empty={t('No buckets in this Region', 'このリージョンにバケットはありません')}
          columnDefinitions={[{id: 'name', header: t('Bucket', 'バケット'), minWidth: 200, cell: b => b.bucketName},
            {id: 'objects', header: t('Objects', 'オブジェクト'), minWidth: 110, cell: b => b.objectCount},
            {id: 'classifiable', header: t('Classifiable', '分類可能'), minWidth: 120, cell: b => b.classifiableObjectCount},
            {id: 'bytes', header: t('Bytes', 'バイト数'), minWidth: 110, cell: b => b.sizeInBytes},
            {id: 'job', header: t('Last job', '最後のジョブ'), minWidth: 280, cell: b => b.jobDetails?.lastJobId ?? '-'}]}/>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2">{t('Create classification job', '分類ジョブを作成')}</Header>}>
      <form onSubmit={submit}>
        <SpaceBetween size="m">
          {identifiers.error && <Alert type="error" header={t('Custom data identifiers could not be loaded', 'カスタムデータ識別子を読み込めませんでした')}>{identifiers.error}</Alert>}
          <FormField label={t('Job name', 'ジョブ名')}><Input value={name} disabled={creating} onChange={e => setName(e.detail.value)}/></FormField>
          <FormField label={t('Buckets to analyze', '検査するバケット')}>
            <Multiselect selectedOptions={chosenBuckets} disabled={creating} placeholder={t('Choose buckets', 'バケットを選択')}
              options={(buckets.items || []).map(b => ({value: b.bucketName, label: b.bucketName}))} onChange={e => setChosenBuckets(e.detail.selectedOptions)}/></FormField>
          <FormField label={t('Custom data identifiers (1 to 30)', 'カスタムデータ識別子（1〜30 個）')}>
            <Multiselect selectedOptions={chosenIdentifiers} disabled={creating} placeholder={t('Choose identifiers', '識別子を選択')}
              options={(identifiers.items || []).map(i => ({value: i.id, label: i.name}))} onChange={e => setChosenIdentifiers(e.detail.selectedOptions)}/></FormField>
          <Button formAction="submit" variant="primary" loading={creating} disabled={creating || !ready}>{t('Create and run job', 'ジョブを作成して実行')}</Button>
          {createError && <Alert type="error" header={t('The job was not created', 'ジョブは作成されませんでした')}>{createError}</Alert>}
          {created && <Alert type="success">{t('Job completed: ', 'ジョブが完了しました: ')}{created}</Alert>}
        </SpaceBetween>
      </form>
    </Container>
  </SpaceBetween>;
}
