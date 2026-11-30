import React, {useCallback, useLayoutEffect, useMemo, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {cloudWatchAIOpsAvailable, cloudWatchAIOpsClient, cloudWatchAIOpsReadSequence} from './cloudwatch-ai-ops.mjs';

export default function CloudWatchAIOps({request, capabilities, region, authenticationRequired, principal,
  origin = globalThis.location?.origin, scopeKey = null}) {
  const {t} = useLocale();
  if (typeof request !== 'function' || !cloudWatchAIOpsAvailable(capabilities, region, {authenticationRequired, principal, origin})) {
    return <Alert type="warning">{t('AI Operations settings are not available in this session.', 'このセッションでは AI Operations の設定を表示できません。')}</Alert>;
  }
  // Region and actor changes retire the old pane before it can show a
  // previous result. Do not retain inventory, selection or errors across it.
  return <Configuration key={JSON.stringify([origin, principal, region, scopeKey])} request={request}
    capabilities={capabilities} region={region} authenticationRequired={authenticationRequired} principal={principal} origin={origin}/>;
}

function Configuration({request, capabilities, region, authenticationRequired, principal, origin}) {
  const {t} = useLocale();
  const [sequence] = useState(cloudWatchAIOpsReadSequence);
  const [view, setView] = useState({rows:null, selected:null, detail:null, busy:true, error:''});
  const api = useMemo(() => cloudWatchAIOpsClient({request, capabilities, region, authenticationRequired, principal, origin}),
    [request, capabilities, region, authenticationRequired, principal, origin]);
  const run = useCallback(async (initial, read) => {
    const owner = sequence.begin();
    setView(old => ({...old, ...initial, busy:true, error:''}));
    try {
      const next = await read(owner.signal);
      if (owner.current()) setView(old => ({...old, ...next, busy:false}));
    } catch (error) {
      if (owner.current()) setView(old => ({...old, busy:false, error:error.message}));
    }
  }, [sequence]);
  const refresh = useCallback(() => run({rows:null, selected:null, detail:null}, async signal => ({rows:await api.list(signal)})), [api, run]);
  useLayoutEffect(() => { refresh(); return sequence.cancel; }, [refresh, sequence]);
  function open(row) {
    run({selected:row, detail:null}, async signal => ({detail:await api.open(row, signal)}));
  }
  function back() {
    sequence.cancel();
    setView(old => ({...old, selected:null, detail:null, busy:false, error:''}));
  }
  const title = t('AI Operations configuration', 'AI Operations の設定');
  const groups = t('Investigation groups', '調査グループ');
  const noValue = t('Not configured', '未設定');
  const code = value => value ? <code className="resource-identifier">{value}</code> : noValue;
  const detail = view.detail;
  return <ContentLayout header={<Header variant="h1" description={t('Region: ', 'リージョン: ') + region} actions={view.selected ?
    <Button onClick={back}>{t('Back to investigation groups', '調査グループ一覧に戻る')}</Button> :
    <Button disabled={view.busy} onClick={refresh}>{t('Refresh investigation groups', '調査グループ一覧を更新')}</Button>}>
    {title}</Header>}>
    <SpaceBetween size="l">
      <Alert type="info">{t('Saved investigation group settings only. The simulator does not run investigations or role activity.',
        '保存済みの調査グループ設定のみ表示します。調査の実行や IAM ロールの引き受けは行いません。')}</Alert>
      {!!view.error && <Alert type="error" header={t('Could not load investigation group settings', '調査グループの設定を取得できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Loading investigation group settings…', '調査グループの設定を読み込み中…')}</Box>}
      {!view.selected && view.rows && <Table ariaLabels={{tableLabel:groups}} trackBy="arn" items={view.rows} header={<Header>{groups}</Header>}
        columnDefinitions={[
          {id:'name', header:t('Name', '名前'), cell:row => <Button variant="inline-link" onClick={() => open(row)}
            ariaLabel={t('View investigation group ', '調査グループを表示: ') + row.name}>{row.name}</Button>},
          {id:'arn', header:'ARN', cell:row => code(row.arn)},
        ]} empty={<Box textAlign="center">{t('No investigation group in this Region', 'このリージョンに調査グループはありません')}</Box>}/>}
      {detail && <Container header={<Header variant="h2">{detail.name}</Header>}><KeyValuePairs columns={2} items={[
        {label:'ARN', value:code(detail.arn)},
        {label:t('Saved retention (days)', '保存済みの保持期間（日）'), value:detail.retention ?? noValue},
        {label:t('Saved IAM role ARN', '保存済みの IAM ロール ARN'), value:code(detail.roleArn)},
        {label:t('Saved encryption key type', '保存済みの暗号化キーの種類'), value:detail.encryption ?? noValue},
        ...(detail.kmsKeyId ? [{label:t('Saved AWS KMS key', '保存済みの AWS KMS キー'), value:code(detail.kmsKeyId)}] : []),
        {label:t('Saved CloudTrail event history setting', '保存済みの CloudTrail イベント履歴設定'), value:detail.history === undefined
          ? noValue : detail.history ? t('Enabled', '有効') : t('Disabled', '無効')},
      ]}/></Container>}
    </SpaceBetween>
  </ContentLayout>;
}
