import React, {useEffect, useMemo, useReducer, useState} from 'react';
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
import {configTypes, createConfigModel, formatTime, resourceKey} from './config-recording.mjs';

// The recorder, the resources it discovered with their configuration history,
// and the REQUIRED_TAGS rules with their evaluation results. Every section
// shows its own error; the lists follow every continuation token.
export default function ConfigRecording({region, request, t}) {
  const [, changed] = useReducer(count => count + 1, 0);
  const model = useMemo(() => createConfigModel({request, region, onChange: changed}), [request, region]);
  useEffect(() => {model.start(); return () => model.dispose();}, [model]);
  const [role, setRole] = useState('');
  const [bucket, setBucket] = useState('');
  const [ruleName, setRuleName] = useState('');
  const [tagKey, setTagKey] = useState('');
  const [tagValues, setTagValues] = useState('');
  const {recorder, resources, history, rules, details, action} = model.state;
  const busy = action.busy;
  const failure = (section, en, ja) => section.error && <Alert type="error" header={t(en, ja)}>{section.error}</Alert>;
  const selectedResource = resources.items.filter(item => history.key === resourceKey(resources.type, item));
  return <SpaceBetween size="l">
    {action.error && <Alert type="error" header={t('The change was refused', '変更は拒否されました')}>{action.error}</Alert>}
    {action.notice && <Alert type="success">{action.notice}</Alert>}
    <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={() => model.start()}>{t('Refresh', '更新')}</Button>}
      description={t('Recording has no background process: a pass runs inside each AWS Config request while the recorder is running. Nothing is delivered to Amazon S3.', 'バックグラウンド処理はありません。レコーダーの稼働中、AWS Config へのリクエストごとに記録が行われます。Amazon S3 への配信は行いません。')}>
      {t('Configuration recorder', '設定レコーダー')}</Header>}>
      <SpaceBetween size="m">
        {failure(recorder, 'The recorder could not be loaded', 'レコーダーを読み込めませんでした')}
        {recorder.value ? <SpaceBetween direction="horizontal" size="l">
          <Box><Box variant="awsui-key-label">{t('Name', '名前')}</Box>{recorder.value.name}</Box>
          <Box><Box variant="awsui-key-label">{t('Recording', '記録')}</Box>{recorder.value.recording ? t('Running', '稼働中') : t('Stopped', '停止中')}</Box>
          <Box><Box variant="awsui-key-label">{t('Last status', '最新のステータス')}</Box>{recorder.value.lastStatus || '-'}</Box>
          <Box><Box variant="awsui-key-label">{t('Delivery channel bucket', '配信チャネルのバケット')}</Box>{recorder.channel?.s3BucketName || '-'}</Box>
          <Button disabled={busy || recorder.loading || !recorder.channel} onClick={() => model.setRecording(recorder.value.name, !recorder.value.recording,
            recorder.value.recording ? t('Recorder stopped', 'レコーダーを停止しました') : t('Recorder started', 'レコーダーを開始しました'))}>
            {recorder.value.recording ? t('Stop recording', '記録を停止') : t('Start recording', '記録を開始')}</Button>
        </SpaceBetween> : !recorder.loading && !recorder.error && <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Role ARN', 'ロール ARN')}><Input value={role} disabled={busy} onChange={({detail}) => setRole(detail.value)}/></FormField>
          <FormField label={t('Delivery channel bucket', '配信チャネルのバケット')}><Input value={bucket} disabled={busy} onChange={({detail}) => setBucket(detail.value)}/></FormField>
          <Button variant="primary" disabled={busy || !role.trim() || !bucket.trim()} onClick={() => model.setUp(role, bucket, t('Recording started', '記録を開始しました'))}>{t('Set up and start recording', '設定して記録を開始')}</Button>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" counter={'(' + resources.items.length + ')'}>{t('Discovered resources', '検出されたリソース')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Resource type', 'リソースタイプ')}>
          <Select selectedOption={{value: resources.type, label: resources.type}} options={configTypes.map(value => ({value, label: value}))}
            onChange={({detail}) => model.selectType(detail.selectedOption.value)}/></FormField>
        {failure(resources, 'The resources could not be loaded', 'リソースを読み込めませんでした')}
        <SelectableTable label={t('Discovered resources', '検出されたリソース')} rowName={item => item.resourceId}
          variant="embedded" items={resources.items} loading={resources.loading} loadingText={t('Loading', '読み込み中')} trackBy="resourceId"
          selectedItems={selectedResource} onSelectionChange={({detail}) => model.selectResource(detail.selectedItems[0])}
          empty={<Box textAlign="center">{t('No resource of this type has been recorded', 'このタイプのリソースは記録されていません')}</Box>}
          columnDefinitions={[{id: 'id', header: t('Resource ID', 'リソース ID'), cell: item => item.resourceId, minWidth: 260},
            {id: 'name', header: t('Name', '名前'), cell: item => item.resourceName || '-', minWidth: 140},
            {id: 'deleted', header: t('Deleted', '削除日時'), cell: item => formatTime(item.resourceDeletionTime) || '-', minWidth: 220}]}/>
        {failure(history, 'The history could not be loaded', '履歴を読み込めませんでした')}
        {history.key && <Table variant="embedded" items={history.items} loading={history.loading} loadingText={t('Loading', '読み込み中')} trackBy="configurationStateId"
          header={<Header variant="h3" counter={'(' + history.items.length + ')'}>{t('Configuration history of', '設定履歴:') + ' ' + history.resource.resourceId}</Header>}
          empty={<Box textAlign="center">{t('No configuration item', '設定項目はありません')}</Box>}
          columnDefinitions={[{id: 'time', header: t('Captured', '取得日時'), cell: item => formatTime(item.configurationItemCaptureTime), minWidth: 220},
            {id: 'status', header: t('Status', 'ステータス'), cell: item => item.configurationItemStatus, minWidth: 190},
            {id: 'tags', header: t('Tags', 'タグ'), cell: item => Object.entries(item.tags || {}).map(([key, value]) => key + '=' + value).join(', ') || '-', minWidth: 160},
            {id: 'configuration', header: t('Stored configuration', '保存された設定'), cell: item => item.configuration || '-', minWidth: 320}]}/>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" counter={'(' + rules.items.length + ')'}
      description={t('Only the managed rule REQUIRED_TAGS is evaluated. Custom Lambda and custom policy rules are refused.', '評価されるのはマネージドルール REQUIRED_TAGS のみです。カスタム Lambda ルールとカスタムポリシールールは拒否されます。')}>
      {t('Rules', 'ルール')}</Header>}>
      <SpaceBetween size="m">
        {failure(rules, 'The rules could not be loaded', 'ルールを読み込めませんでした')}
        <SelectableTable label={t('REQUIRED_TAGS rules', 'REQUIRED_TAGS ルール')} rowName={rule => rule.name}
          variant="embedded" items={rules.items} loading={rules.loading} loadingText={t('Loading', '読み込み中')} trackBy="name"
          selectedItems={rules.items.filter(rule => rule.name === details.rule)} onSelectionChange={({detail}) => model.selectRule(detail.selectedItems[0]?.name)}
          header={<Header variant="h3" actions={<Button disabled={busy || !details.rule} onClick={() => model.deleteRule(details.rule, t('Rule deleted', 'ルールを削除しました'))}>{t('Delete rule', 'ルールを削除')}</Button>}>{t('REQUIRED_TAGS rules', 'REQUIRED_TAGS ルール')}</Header>}
          empty={<Box textAlign="center">{t('No rules', 'ルールはありません')}</Box>}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), cell: rule => rule.name, minWidth: 180},
            {id: 'compliance', header: t('Compliance', 'コンプライアンス'), cell: rule => rule.compliance || '-', minWidth: 190},
            {id: 'parameters', header: t('Parameters', 'パラメータ'), cell: rule => rule.parameters, minWidth: 260}]}/>
        {failure(details, 'The evaluation results could not be loaded', '評価結果を読み込めませんでした')}
        {details.rule && <Table variant="embedded" items={details.items} loading={details.loading} loadingText={t('Loading', '読み込み中')}
          trackBy={item => item.EvaluationResultIdentifier?.EvaluationResultQualifier?.ResourceType + ' ' + item.EvaluationResultIdentifier?.EvaluationResultQualifier?.ResourceId}
          header={<Header variant="h3" counter={'(' + details.items.length + ')'}>{t('Evaluation results of', '評価結果:') + ' ' + details.rule}</Header>}
          empty={<Box textAlign="center">{t('No evaluation result', '評価結果はありません')}</Box>}
          columnDefinitions={[{id: 'type', header: t('Resource type', 'リソースタイプ'), cell: item => item.EvaluationResultIdentifier?.EvaluationResultQualifier?.ResourceType, minWidth: 220},
            {id: 'id', header: t('Resource ID', 'リソース ID'), cell: item => item.EvaluationResultIdentifier?.EvaluationResultQualifier?.ResourceId, minWidth: 260},
            {id: 'compliance', header: t('Compliance', 'コンプライアンス'), cell: item => item.ComplianceType, minWidth: 170},
            {id: 'recorded', header: t('Evaluated', '評価日時'), cell: item => formatTime(item.ResultRecordedTime), minWidth: 220}]}/>}
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Rule name', 'ルール名')}><Input value={ruleName} disabled={busy} onChange={({detail}) => setRuleName(detail.value)}/></FormField>
          <FormField label={t('Required tag key', '必須タグキー')}><Input value={tagKey} disabled={busy} onChange={({detail}) => setTagKey(detail.value)}/></FormField>
          <FormField label={t('Allowed values, comma-separated (optional)', '許可する値（カンマ区切り、任意）')}><Input value={tagValues} disabled={busy} onChange={({detail}) => setTagValues(detail.value)}/></FormField>
          <Button variant="primary" disabled={busy || !ruleName.trim() || !tagKey} onClick={async () => {
            if (await model.putRule(ruleName, tagKey, tagValues, t('Rule saved', 'ルールを保存しました'))) {setRuleName(''); setTagKey(''); setTagValues('');}
          }}>{t('Save rule', 'ルールを保存')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
