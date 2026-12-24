import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {MedicalJobsView, formatTime, medicalJobTypes, validBucket, validJobName, validKey, validRole} from './comprehendmedical-jobs.mjs';

const empty = {inputBucket: '', inputKey: '', outputBucket: '', outputKey: '', roleArn: '', name: ''};

// Analysis jobs of one type, the detail of one job and a start form. The list
// follows every NextToken the API returns.
export default function ComprehendMedicalJobs({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [form, setForm] = useState(empty);
  useEffect(() => {
    const current = new MedicalJobsView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.load();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const field = (key, label, valid, hint) => <FormField label={label} errorText={form[key] && !valid(form[key]) ? hint : undefined}>
    <Input value={form[key]} disabled={state.starting} onChange={e => setForm({...form, [key]: e.detail.value})}/></FormField>;
  const ready = validBucket(form.inputBucket) && validBucket(form.outputBucket) && validKey(form.inputKey) && validKey(form.outputKey) && validRole(form.roleArn) && validJobName(form.name);
  const selected = state.jobs?.find(job => job.JobId === state.jobId);
  const detail = state.detail;
  return <SpaceBetween size="l">
    <Alert type="info">{t('Use synthetic text only. DetectPHI and PHIDetection jobs find protected health information that has a written form, such as a date or a labelled identifier, with the simulator\'s own rules. They miss most names and are no de-identification tool. No clinical language model exists: a job of any other type is recorded as FAILED with the reason, and DetectEntitiesV2 and the Infer operations are not served. A job has ended when its start answers, so stopping is refused.',
      '合成した文章だけを使ってください。DetectPHI と PHIDetection ジョブは、日付やラベル付きの ID のように書式で見分けられる保護対象保健情報を、シミュレーター独自の規則で見つけます。多くの名前は見つからず、匿名化には使えません。臨床言語モデルはないため、ほかの種類のジョブは理由付きで FAILED として記録され、DetectEntitiesV2 と Infer 系の操作は提供されません。ジョブは開始の応答までに終わるため、停止は拒否されます。')}</Alert>
    <Container header={<Header variant="h2" counter={state.jobs ? '(' + state.jobs.length + ')' : undefined}>{t('Analysis jobs', '分析ジョブ')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Job type', 'ジョブの種類')}>
          <Select selectedOption={{value: state.type, label: state.type}} options={medicalJobTypes.map(value => ({value, label: value}))}
            onChange={e => view.current.selectType(e.detail.selectedOption.value)}/></FormField>
        {state.listError && <Alert type="error">{state.listError}</Alert>}
        <SelectableTable label={t('Analysis jobs', '分析ジョブ')} rowName={job => (job.JobName ?? '') + ' ' + job.JobId}
          items={state.jobs || []} loading={state.jobs === null} trackBy="JobId" variant="embedded"
          selectedItems={selected ? [selected] : []} onSelectionChange={e => view.current.selectJob(e.detail.selectedItems[0].JobId)}
          empty={t('No jobs', 'ジョブはありません')}
          columnDefinitions={[{id: 'id', header: t('Job ID', 'ジョブ ID'), minWidth: 280, cell: job => job.JobId},
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: job => job.JobName ?? '-'},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 100, cell: job => job.JobStatus},
            {id: 'submitted', header: t('Submitted', '送信日時'), minWidth: 200, cell: job => formatTime(job.SubmitTime)}]}/>
      </SpaceBetween>
    </Container>
    {state.jobId && <Container header={<Header variant="h2">{t('Job ', 'ジョブ ')}{state.jobId}</Header>}>
      {state.detailError ? <Alert type="error">{state.detailError}</Alert> : detail ? <KeyValuePairs columns={2} items={[
        {label: t('Status', 'ステータス'), value: detail.JobStatus},
        {label: t('Message', 'メッセージ'), value: detail.Message ?? '-'},
        {label: t('Submitted', '送信日時'), value: formatTime(detail.SubmitTime)},
        {label: t('Ended', '終了日時'), value: formatTime(detail.EndTime)},
        {label: t('Input', '入力'), value: 's3://' + detail.InputDataConfig?.S3Bucket + '/' + (detail.InputDataConfig?.S3Key ?? '')},
        {label: t('Output', '出力'), value: 's3://' + detail.OutputDataConfig?.S3Bucket + '/' + (detail.OutputDataConfig?.S3Key ?? '')},
        ...(detail.ManifestFilePath ? [{label: t('Manifest', 'マニフェスト'), value: detail.ManifestFilePath}] : []),
        ...(detail.ModelVersion ? [{label: t('Rules', '規則'), value: detail.ModelVersion}] : []),
        {label: t('Data access role', 'データアクセスロール'), value: detail.DataAccessRoleArn},
        {label: t('Language', '言語'), value: detail.LanguageCode}]}/> : t('Loading', '読み込み中')}
    </Container>}
    <Container header={<Header variant="h2">{t('Start job', 'ジョブを開始')}</Header>}>
      <form onSubmit={e => {e.preventDefault(); view.current.start(form).then(() => {if (!view.current.state.startError) setForm(empty);});}}>
        <SpaceBetween size="m">
          {field('name', t('Job name (optional)', 'ジョブ名（任意）'), validJobName, t('Use letters, digits, spaces and _.:/=+-%@.', '英数字、空白、_.:/=+-%@ を使ってください。'))}
          {field('inputBucket', t('Input S3 bucket', '入力 S3 バケット'), validBucket, t('Use 3 to 63 lowercase letters, digits, periods, hyphens or underscores.', '小文字、数字、ピリオド、ハイフン、アンダースコアで 3〜63 文字にしてください。'))}
          {field('inputKey', t('Input S3 key (optional)', '入力 S3 キー（任意）'), validKey, t('Sequential slashes (//) are not allowed.', '連続したスラッシュ (//) は使えません。'))}
          {field('outputBucket', t('Output S3 bucket', '出力 S3 バケット'), validBucket, t('Use 3 to 63 lowercase letters, digits, periods, hyphens or underscores.', '小文字、数字、ピリオド、ハイフン、アンダースコアで 3〜63 文字にしてください。'))}
          {field('outputKey', t('Output S3 key (optional)', '出力 S3 キー（任意）'), validKey, t('Sequential slashes (//) are not allowed.', '連続したスラッシュ (//) は使えません。'))}
          {field('roleArn', t('Data access role ARN', 'データアクセスロール ARN'), validRole, t('Enter an IAM role ARN.', 'IAM ロールの ARN を入力してください。'))}
          {state.startError && <Alert type="error">{state.startError}</Alert>}
          {state.started && <Alert type="success">{t('Started job ', 'ジョブを開始しました: ')}{state.started}</Alert>}
          <Button formAction="submit" variant="primary" disabled={state.starting || !ready}>{t('Start ', '開始: ')}{state.type}</Button>
        </SpaceBetween>
      </form>
    </Container>
  </SpaceBetween>;
}
