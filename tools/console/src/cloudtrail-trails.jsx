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
import {CloudTrailEventHistory, CloudTrailLogging} from './cloudtrail-events.jsx';
import {cloudTrailHistoryOnly, cloudTrailReadSequence, cloudTrailTrailsAvailable, cloudTrailTrailsClient} from './cloudtrail-trails.mjs';

export default function CloudTrailTrails({request, capabilities, authenticationRequired, region, principal,
  origin = globalThis.location?.origin, scopeKey = null}) {
  const {t} = useLocale();
  if (typeof request === 'function' && cloudTrailHistoryOnly(capabilities, region)) return (
    <ContentLayout header={<Header variant="h1" description={t('Region', 'リージョン') + ': ' + region}>CloudTrail</Header>}>
      <CloudTrailEventHistory request={request} region={region}/>
    </ContentLayout>
  );
  if (typeof request !== 'function' || !cloudTrailTrailsAvailable(capabilities, authenticationRequired, region, principal, origin)) return (
    <Alert type="warning" header={t('CloudTrail Trails unavailable', 'CloudTrail 証跡を表示できません')}>
      {t('Use a normal signed-in local session in a supported Region.', '対応リージョンで通常のローカルセッションにサインインしてください。')}
    </Alert>
  );
  // Retire the old view before painting a changed Region or session.
  return <TrailsPane key={JSON.stringify([origin, principal, region, scopeKey])}
    request={request} capabilities={capabilities} authenticationRequired={authenticationRequired}
    region={region} principal={principal} origin={origin}/>;
}
export {CloudTrailTrails};

function TrailsPane({request, capabilities, authenticationRequired, region, principal, origin}) {
  const {t} = useLocale();
  const [sequence] = useState(cloudTrailReadSequence);
  const [view, setView] = useState({rows:null, selected:null, detail:null, busy:true, error:''});
  const api = useMemo(() => cloudTrailTrailsClient({request, capabilities, authenticationRequired, region, principal, origin}),
    [request, capabilities, authenticationRequired, region, principal, origin]);
  const run = useCallback(async (initial, read) => {
    const current = sequence.begin();
    setView(old => ({...old, ...initial, busy:true, error:''}));
    try {
      const update = await read(current.signal);
      if (current.active()) setView(old => ({...old, ...update, busy:false}));
    } catch (error) {
      if (current.active()) setView(old => ({...old, busy:false, error:error.message}));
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

  const title = t('Trails', '証跡');
  const homeRegion = t('Home Region', 'ホームリージョン');
  const noValue = t('Not configured', '未設定');
  const savedSetting = value => value === undefined ? noValue : value ? t('Enabled', '有効') : t('Disabled', '無効');
  const code = value => value ? <code className="resource-identifier">{value}</code> : noValue;
  const settings = view.detail;
  const destination = settings && [
    {label:t('S3 bucket (saved name)', 'S3 バケット (保存済みの名前)'), value:code(settings.bucket)},
    {label:t('S3 key prefix', 'S3 キープレフィックス'), value:code(settings.prefix)},
    ...(settings.logGroup ? [{label:t('CloudWatch Logs group ARN', 'CloudWatch Logs グループ ARN'), value:code(settings.logGroup)}] : []),
    ...(settings.logRole ? [{label:t('CloudWatch Logs role ARN', 'CloudWatch Logs ロール ARN'), value:code(settings.logRole)}] : []),
    ...(settings.snsARN || settings.snsTopic ? [{label:t('SNS topic', 'SNS トピック'), value:code(settings.snsARN || settings.snsTopic)}] : []),
    ...(settings.kmsKey ? [{label:t('KMS key', 'KMS キー'), value:code(settings.kmsKey)}] : []),
  ];
  return <ContentLayout header={<Header variant="h1" description={`${homeRegion}: ${region}`} actions={view.selected ?
    <Button onClick={back}>{t('Back to trails', '証跡一覧に戻る')}</Button> :
    <Button disabled={view.busy} onClick={refresh}>{t('Refresh trails', '証跡一覧を更新')}</Button>
  }>{title}</Header>}>
    <SpaceBetween size="l">
      <Alert type="info">{t('Trails are saved settings: no log file is delivered. The event history on the trail list is kept with or without a trail.',
        '証跡は保存された設定であり、ログファイルは配信しません。証跡一覧のイベント履歴は、証跡の有無にかかわらず記録されます。')}</Alert>
      {!!view.error && <Alert type="error" header={t('Could not load trails', '証跡を取得できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Loading CloudTrail settings…', 'CloudTrail の設定を読み込み中…')}</Box>}
      {!view.selected && view.rows && <Table ariaLabels={{tableLabel:title}} trackBy="arn" items={view.rows} columnDefinitions={[
        {id:'name', header:t('Name', '名前'), cell:row => <Button variant="inline-link" onClick={() => open(row)}
          ariaLabel={t('View trail', '証跡を表示') + ' ' + row.name}>{row.name}</Button>},
        {id:'region', header:homeRegion, cell:row => row.homeRegion},
        {id:'arn', header:'ARN', cell:row => code(row.arn)},
      ]} empty={<Box textAlign="center">{t('No trails in this home Region', 'このホームリージョンに証跡はありません')}</Box>}/>}
      {settings && <Container header={<Header variant="h2">{settings.name}</Header>}>
        <KeyValuePairs columns={2} items={[
          {label:'ARN', value:code(settings.arn)}, {label:homeRegion, value:settings.homeRegion},
          {label:t('Saved multi-Region setting', '保存済みのマルチリージョン設定'), value:savedSetting(settings.multiRegion)},
          {label:t('Saved log file validation', '保存済みのログファイル検証設定'), value:savedSetting(settings.logValidation)},
          {label:t('Saved global service events setting', '保存済みのグローバルサービスイベント設定'), value:savedSetting(settings.globalEvents)},
          ...destination,
        ]}/>
      </Container>}
      {settings && <CloudTrailLogging key={settings.arn} request={request} region={region} arn={settings.arn}/>}
      {!view.selected && <CloudTrailEventHistory request={request} region={region}/>}
    </SpaceBetween>
  </ContentLayout>;
}
