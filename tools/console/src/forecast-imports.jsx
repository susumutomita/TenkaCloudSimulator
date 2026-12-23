import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {call, groupBody, importBody, listAll, loaded, select, statisticRows} from './forecast-imports.mjs';

// Dataset import jobs and the datasets of a dataset group. Datasets and
// dataset groups themselves are created and deleted in the catalog view.
export default function ForecastImports({region, request, onPending}) {
  const {t} = useLocale();
  const [datasets, setDatasets] = useState([]);
  const [groups, setGroups] = useState([]);
  const [jobs, setJobs] = useState([]);
  const [listError, setListError] = useState(null);
  const [job, setJob] = useState(select(''));
  const [group, setGroup] = useState(select(''));
  const [chosen, setChosen] = useState(new Set());
  const [form, setForm] = useState({name: '', dataset: '', path: '', role: '', mode: 'FULL', timestampFormat: ''});
  const [importNotice, setImportNotice] = useState(null);
  const [groupNotice, setGroupNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  const currentGroup = useRef('');
  useEffect(() => () => { active.current?.abort(); active.current = null; onPending?.(false); }, []);

  // run serializes requests; a newer one aborts the older, and a failure is
  // reported only by the section that ran it.
  async function run(task, onError) {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true);
    try {
      await task(controller.signal);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') onError(error.message);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  const loadLists = () => run(async signal => {
    const [d, g, j] = [await listAll(request, region, 'ListDatasets', 'Datasets', signal),
      await listAll(request, region, 'ListDatasetGroups', 'DatasetGroups', signal),
      await listAll(request, region, 'ListDatasetImportJobs', 'DatasetImportJobs', signal)];
    setListError(null); setDatasets(d); setGroups(g); setJobs(j);
    setJob(state => j.some(x => x.DatasetImportJobArn === state.arn) ? state : select(''));
    setGroup(state => g.some(x => x.DatasetGroupArn === state.arn) ? state : select(''));
  }, message => { setListError(message); setDatasets([]); setGroups([]); setJobs([]); });
  useEffect(() => { loadLists(); }, [region]);

  const chooseJob = arn => {
    setJob(select(arn));
    if (arn) run(signal => call(request, region, 'DescribeDatasetImportJob', {DatasetImportJobArn: arn}, signal)
      .then(detail => setJob(state => loaded(state, arn, detail, null))), message => setJob(state => loaded(state, arn, null, message)));
  };
  const chooseGroup = arn => {
    currentGroup.current = arn || '';
    setGroup(select(arn)); setChosen(new Set()); setGroupNotice(null);
    if (arn) run(signal => call(request, region, 'DescribeDatasetGroup', {DatasetGroupArn: arn}, signal).then(detail => {
      setGroup(state => loaded(state, arn, detail, null));
      // A late answer for an earlier group must not set this group's datasets.
      if (currentGroup.current === arn) setChosen(new Set(detail.DatasetArns || []));
    }), message => setGroup(state => loaded(state, arn, null, message)));
  };

  const startImport = () => run(async signal => {
    const {body, error} = importBody(form);
    if (error) throw Error(error);
    const created = await call(request, region, 'CreateDatasetImportJob', body, signal);
    setJobs(await listAll(request, region, 'ListDatasetImportJobs', 'DatasetImportJobs', signal));
    const detail = await call(request, region, 'DescribeDatasetImportJob', {DatasetImportJobArn: created.DatasetImportJobArn}, signal);
    setJob(loaded(select(created.DatasetImportJobArn), created.DatasetImportJobArn, detail, null));
    setImportNotice(detail.Status === 'ACTIVE' ? {type: 'success', message: t('Import job ACTIVE', 'インポートジョブは ACTIVE です')}
      : {type: 'error', message: detail.Status + ': ' + (detail.Message || '')});
  }, message => setImportNotice({type: 'error', message}));

  const deleteJob = arn => run(async signal => {
    await call(request, region, 'DeleteDatasetImportJob', {DatasetImportJobArn: arn}, signal);
    setJobs(await listAll(request, region, 'ListDatasetImportJobs', 'DatasetImportJobs', signal));
    setJob(state => state.arn === arn ? select('') : state);
    setImportNotice({type: 'success', message: t('Import job deleted', 'インポートジョブを削除しました')});
  }, message => setImportNotice({type: 'error', message}));

  const saveGroup = () => run(async signal => {
    const body = groupBody(group, chosen);
    if (!body) throw Error(t('Choose a dataset group first.', '先にデータセットグループを選択してください。'));
    await call(request, region, 'UpdateDatasetGroup', body, signal);
    const detail = await call(request, region, 'DescribeDatasetGroup', {DatasetGroupArn: body.DatasetGroupArn}, signal);
    setGroup(state => loaded(state, body.DatasetGroupArn, detail, null));
    setGroupNotice({type: 'success', message: t('Dataset group updated', 'データセットグループを更新しました')});
  }, message => setGroupNotice({type: 'error', message}));

  const datasetOptions = datasets.map(d => ({value: d.DatasetArn, label: d.DatasetName + ' (' + d.Domain + ', ' + d.DatasetType + ')'}));
  const groupOptions = groups.map(g => ({value: g.DatasetGroupArn, label: g.DatasetGroupName}));
  const detail = job.detail;
  return <Container header={<Header variant="h2" description={t('Dataset imports read one CSV object from the local S3 store through a role. Predictors and forecasts use the simulator\'s own baseline, not an Amazon Forecast algorithm.',
    'データセットのインポートはロール経由でローカル S3 の CSV オブジェクトを 1 つ読み込みます。予測子と予測は、Amazon Forecast のアルゴリズムではなく、シミュレーター独自の基準手法で計算します。')}
    actions={<Button disabled={busy} onClick={loadLists}>{t('Refresh', '更新')}</Button>}>{t('Dataset imports and groups', 'データセットのインポートとグループ')}</Header>}>
    <SpaceBetween size="l">
      {listError && <Alert type="error">{listError}</Alert>}
      <SelectableTable label={t('Dataset import jobs', 'データセットインポートジョブ')} rowName={r => r.DatasetImportJobName}
        items={jobs} trackBy="DatasetImportJobArn" variant="embedded" empty={<Box>{t('No import jobs', 'インポートジョブはありません')}</Box>}
        selectedItems={jobs.filter(j => j.DatasetImportJobArn === job.arn)} onSelectionChange={({detail}) => !busy && chooseJob(detail.selectedItems[0]?.DatasetImportJobArn)}
        header={<Header variant="h3" counter={'(' + jobs.length + ')'}>{t('Dataset import jobs', 'データセットインポートジョブ')}</Header>}
        columnDefinitions={[{id: 'name', header: t('Name', '名前'), cell: r => r.DatasetImportJobName, minWidth: 140},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.Status, minWidth: 130},
          {id: 'mode', header: t('Mode', 'モード'), cell: r => r.ImportMode, minWidth: 110},
          {id: 'path', header: t('Source', 'ソース'), cell: r => r.DataSource?.S3Config?.Path, minWidth: 200},
          {id: 'actions', header: t('Actions', '操作'), cell: r => <Button variant="inline-link" disabled={busy} onClick={() => deleteJob(r.DatasetImportJobArn)}>{t('Delete', '削除')}</Button>, minWidth: 100}]}/>
      {job.error && <Alert type="error">{job.error}</Alert>}
      {detail && <SpaceBetween size="s">
        {detail.Message && <Alert type="warning">{detail.Message}</Alert>}
        <Box>{t('Data size (GB): ', 'データサイズ (GB): ') + (detail.DataSize ?? '-')}</Box>
        <Table items={statisticRows(detail.FieldStatistics)} trackBy="key" variant="embedded" empty={<Box>{t('No statistics', '統計はありません')}</Box>}
          header={<Header variant="h3">{t('Field statistics', 'フィールド統計')}</Header>}
          columnDefinitions={[{id: 'field', header: t('Field', 'フィールド'), cell: r => r.field, minWidth: 120},
            {id: 'count', header: 'Count', cell: r => r.count, minWidth: 80}, {id: 'distinct', header: 'Distinct', cell: r => r.distinct, minWidth: 80},
            {id: 'nulls', header: 'Null', cell: r => r.nulls, minWidth: 70}, {id: 'nans', header: 'NaN', cell: r => r.nans, minWidth: 70},
            {id: 'min', header: 'Min', cell: r => r.min, minWidth: 80}, {id: 'max', header: 'Max', cell: r => r.max, minWidth: 80},
            {id: 'avg', header: 'Avg', cell: r => r.avg, minWidth: 100}, {id: 'stddev', header: 'Stddev', cell: r => r.stddev, minWidth: 100}]}/>
      </SpaceBetween>}
      <SpaceBetween size="s">
        <Header variant="h3">{t('Import data', 'データをインポート')}</Header>
        <FormField label={t('Job name', 'ジョブ名')}><Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
        <FormField label={t('Dataset', 'データセット')}>
          <Select selectedOption={datasetOptions.find(o => o.value === form.dataset) || null} options={datasetOptions} disabled={busy || !datasetOptions.length}
            placeholder={t('Choose a dataset', 'データセットを選択')} onChange={({detail}) => setForm(f => ({...f, dataset: detail.selectedOption.value}))}/>
        </FormField>
        <FormField label={t('S3 object path', 'S3 オブジェクトのパス')}><Input value={form.path} disabled={busy} placeholder="s3://bucket/key.csv" onChange={({detail}) => setForm(f => ({...f, path: detail.value}))}/></FormField>
        <FormField label={t('IAM role ARN', 'IAM ロール ARN')}><Input value={form.role} disabled={busy} onChange={({detail}) => setForm(f => ({...f, role: detail.value}))}/></FormField>
        <FormField label={t('Timestamp format', 'タイムスタンプ形式')}>
          <Select selectedOption={{value: form.timestampFormat, label: form.timestampFormat || t('Default (yyyy-MM-dd HH:mm:ss)', '既定 (yyyy-MM-dd HH:mm:ss)')}} disabled={busy}
            options={[{value: '', label: t('Default (yyyy-MM-dd HH:mm:ss)', '既定 (yyyy-MM-dd HH:mm:ss)')}, {value: 'yyyy-MM-dd', label: 'yyyy-MM-dd'}, {value: 'yyyy-MM-dd HH:mm:ss', label: 'yyyy-MM-dd HH:mm:ss'}]}
            onChange={({detail}) => setForm(f => ({...f, timestampFormat: detail.selectedOption.value}))}/>
        </FormField>
        <FormField label={t('Import mode', 'インポートモード')}>
          <Select selectedOption={{value: form.mode, label: form.mode}} disabled={busy} options={[{value: 'FULL', label: 'FULL'}, {value: 'INCREMENTAL', label: 'INCREMENTAL'}]}
            onChange={({detail}) => setForm(f => ({...f, mode: detail.selectedOption.value}))}/>
        </FormField>
        <Button variant="primary" disabled={busy} onClick={startImport}>{t('Start import', 'インポートを開始')}</Button>
        {importNotice && <Alert type={importNotice.type}>{importNotice.message}</Alert>}
      </SpaceBetween>
      <SpaceBetween size="s">
        <Header variant="h3">{t('Datasets of a dataset group', 'データセットグループのデータセット')}</Header>
        <FormField label={t('Dataset group', 'データセットグループ')} errorText={group.error}>
          <Select selectedOption={groupOptions.find(o => o.value === group.arn) || null} options={groupOptions} disabled={busy || !groupOptions.length}
            placeholder={t('Choose a dataset group', 'データセットグループを選択')} onChange={({detail}) => chooseGroup(detail.selectedOption.value)}/>
        </FormField>
        {group.status === 'loaded' && <SpaceBetween size="xs">
          {datasets.map(d => <Checkbox key={d.DatasetArn} checked={chosen.has(d.DatasetArn)} disabled={busy}
            onChange={({detail}) => setChosen(previous => { const next = new Set(previous); if (detail.checked) next.add(d.DatasetArn); else next.delete(d.DatasetArn); return next; })}>
            {d.DatasetName + ' (' + d.Domain + ', ' + d.DatasetType + ')'}</Checkbox>)}
          <Button disabled={busy || group.status !== 'loaded'} onClick={saveGroup}>{t('Save datasets', 'データセットを保存')}</Button>
        </SpaceBetween>}
        {groupNotice && <Alert type={groupNotice.type}>{groupNotice.message}</Alert>}
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}
