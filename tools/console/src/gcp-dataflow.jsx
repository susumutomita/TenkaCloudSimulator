import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {cancellable, counterOf, dataflow, stateOf} from './gcp-dataflow.mjs';

const emptyForm = {name: '', inputFile: 'gs://', output: 'gs://'};

export default function GCPDataflowView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const [location, setLocation] = useState(capability.locations[0]);
  const api = useMemo(() => dataflow(request, capability, location), [request, capability, location]);
  const [page, setPage] = useState('list'), [jobs, setJobs] = useState([]), [detail, setDetail] = useState(null);
  const [form, setForm] = useState(emptyForm), [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError('');
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) show();
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  const list = () => perform(async signal => {
    const found = await api.list(signal);
    return () => { setJobs(found); setPage('list'); setDetail(null); };
  });
  // open shows the job whose ID begin returns.
  const open = begin => perform(async signal => {
    const found = await api.get(await begin(signal), signal);
    return () => { setDetail(found); setPage('detail'); };
  });
  useEffect(() => { setJobs([]); setPage('list'); setDetail(null); list(); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(list), [shell, api]);

  const job = detail?.job, options = job?.environment.sdkPipelineOptions.options;
  const field = (key, label, description) => <FormField label={label} description={description} controlId={'gcp-dataflow-' + key}>
    <Input value={form[key]} disabled={loading} spellcheck={false} onChange={event => setForm(current => ({...current, [key]: event.detail.value}))}/></FormField>;
  const refresh = <Button iconName="refresh" disabled={loading} onClick={() => page === 'detail' ? open(async () => job.id) : list()}>{t('Refresh', '更新')}</Button>;
  const back = <Button formAction="none" disabled={loading} onClick={list}>{t('Back to jobs', 'ジョブ一覧に戻る')}</Button>;

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('The template Word_Count counts the words of objects in the simulated Cloud Storage. It runs in the simulator process, without worker VMs.', 'テンプレート Word_Count は、シミュレーターの Cloud Storage にあるオブジェクトの単語を数えます。ワーカー VM は使わず、シミュレーターのプロセス内で実行します。')}>
    {page === 'list' ? t('Jobs', 'ジョブ') : page === 'create' ? t('Create job from template', 'テンプレートからジョブを作成') : job.name}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {page === 'list' && <SpaceBetween size="l">
        <FormField label={t('Regional endpoint', 'リージョン エンドポイント')} controlId="gcp-dataflow-location">
          <Select selectedOption={{value: location, label: location}} options={capability.locations.map(value => ({value, label: value}))}
            disabled={loading} onChange={event => setLocation(event.detail.selectedOption.value)}/>
        </FormField>
        <Table items={jobs} trackBy="id" loading={loading} loadingText={t('Loading jobs', 'ジョブを読み込み中')} columnDefinitions={[
          {id: 'name', header: t('Job name', 'ジョブ名'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => open(async () => item.id)}>{item.name}</Button>},
          {id: 'state', header: t('Status', 'ステータス'), cell: item => stateOf(item)},
          {id: 'created', header: t('Created', '作成日時'), cell: item => item.createTime},
          {id: 'id', header: t('Job ID', 'ジョブ ID'), cell: item => item.id}]}
          header={<Header variant="h2" counter={'(' + jobs.length + ')'} actions={<SpaceBetween direction="horizontal" size="s">{refresh}
            <Button variant="primary" disabled={loading} onClick={() => { setForm(emptyForm); setError(''); setPage('create'); }}>{t('Create job from template', 'テンプレートからジョブを作成')}</Button></SpaceBetween>}>{t('Jobs', 'ジョブ')}</Header>}
          empty={<Box textAlign="center">{t('No jobs in this location.', 'このロケーションにジョブはありません。')}</Box>}/>
      </SpaceBetween>}
      {page === 'create' && <form onSubmit={event => { event.preventDefault(); open(signal => api.launch(form, signal)); }}>
        <Form actions={<SpaceBetween direction="horizontal" size="s">{back}<Button variant="primary" formAction="submit" loading={loading} disabled={!form.name}>{t('Run job', 'ジョブを実行')}</Button></SpaceBetween>}>
          <Container header={<Header variant="h2" description={location}>Word_Count</Header>}><SpaceBetween size="m">
            {field('name', t('Job name', 'ジョブ名'), t('Lowercase letters, digits and hyphens.', '英小文字、数字、ハイフンを使用できます。'))}
            {field('inputFile', t('Input files in Cloud Storage', 'Cloud Storage の入力ファイル'), t('gs://BUCKET/PATTERN, for example gs://texts/in/*.txt', 'gs://バケット/パターン（例: gs://texts/in/*.txt）'))}
            {field('output', t('Output prefix in Cloud Storage', 'Cloud Storage の出力先プレフィックス'), t('gs://BUCKET/PREFIX. The first file is PREFIX-00000-of-NNNNN.', 'gs://バケット/プレフィックス。最初のファイルは「プレフィックス-00000-of-NNNNN」です。'))}
          </SpaceBetween></Container>
        </Form>
      </form>}
      {page === 'detail' && <SpaceBetween size="l">
        <SpaceBetween direction="horizontal" size="s">{back}{refresh}
          <Button disabled={loading || !cancellable(job)} onClick={() => open(async signal => { await api.cancel(job.id, signal); return job.id; })}>{t('Cancel job', 'ジョブをキャンセル')}</Button>
        </SpaceBetween>
        <Container><KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: stateOf(job)}, {label: t('Job ID', 'ジョブ ID'), value: job.id}, {label: t('Location', 'ロケーション'), value: job.location},
          {label: t('Created', '作成日時'), value: job.createTime}, {label: t('Started', '開始日時'), value: job.startTime || '—'}, {label: t('Last state change', '最後の状態変更'), value: job.currentStateTime},
          {label: t('Input files', '入力ファイル'), value: options.inputFile}, {label: t('Output prefix', '出力先プレフィックス'), value: options.output}, {label: t('Template', 'テンプレート'), value: options.templateLocation}]}/></Container>
        <Table items={detail.messages} trackBy="id" wrapLines header={<Header variant="h2">{t('Job messages', 'ジョブ メッセージ')}</Header>} columnDefinitions={[
          {id: 'time', header: t('Time', '時刻'), minWidth: 230, cell: item => item.time},
          {id: 'importance', header: t('Severity', '重大度'), cell: item => item.messageImportance.replace('JOB_MESSAGE_', '')},
          {id: 'text', header: t('Message', 'メッセージ'), minWidth: 240, cell: item => item.messageText}]}/>
        <Table items={detail.metrics} trackBy={counterOf} wrapLines header={<Header variant="h2" description={t('Counted when the job was done.', 'ジョブの完了時に記録した値です。')}>{t('Metrics', '指標')}</Header>} columnDefinitions={[
          {id: 'counter', header: t('Counter', 'カウンタ'), minWidth: 240, cell: counterOf},
          {id: 'value', header: t('Value', '値'), cell: item => item.scalar}]}
          empty={<Box textAlign="center">{t('Only a job that is done has metrics.', '指標があるのは完了したジョブだけです。')}</Box>}/>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
