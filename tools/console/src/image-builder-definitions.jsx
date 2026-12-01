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
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';
import {imageBuilderDefinitionsAvailable, imageBuilderDefinitionsClient, imageBuilderReadSequence} from './image-builder-definitions.mjs';

export default function ImageBuilderDefinitions({request, capabilities, authenticationRequired, region, principal,
  origin = globalThis.location?.origin, scopeKey = null}) {
  const {t} = useLocale();
  if (typeof request !== 'function' || !imageBuilderDefinitionsAvailable(capabilities, authenticationRequired, region, principal, origin)) return (
    <Alert type="warning" header={t('Image Builder definitions unavailable', 'Image Builder の設定を表示できません')}>
      {t('Use a normal signed-in local operator session in a supported Region.', '対応リージョンで通常のローカル運営者セッションにサインインしてください。')}
    </Alert>
  );
  return <DefinitionsPane key={JSON.stringify([origin, principal, region, scopeKey])} request={request}
    capabilities={capabilities} authenticationRequired={authenticationRequired} region={region} principal={principal} origin={origin}/>;
}
export {ImageBuilderDefinitions};

function DefinitionsPane({request, capabilities, authenticationRequired, region, principal, origin}) {
  const {t} = useLocale();
  const [sequence] = useState(imageBuilderReadSequence);
  const [view, setView] = useState({kind:'distribution', rows:null, selected:null, detail:null, busy:true, error:''});
  const api = useMemo(() => imageBuilderDefinitionsClient({request, capabilities, authenticationRequired, region, principal, origin}),
    [request, capabilities, authenticationRequired, region, principal, origin]);
  const run = useCallback(async (change, read) => {
    const current = sequence.begin();
    setView(old => ({...old, ...change, busy:true, error:''}));
    try {
      const update = await read(current.signal);
      if (current.active()) setView(old => ({...old, ...update, busy:false}));
    } catch (error) {
      if (current.active()) setView(old => ({...old, busy:false, error:error.message}));
    }
  }, [sequence]);
  const list = useCallback(kind => run({kind, rows:null, selected:null, detail:null},
    async signal => ({rows:await api.list(kind, signal)})), [api, run]);
  useLayoutEffect(() => { list('distribution'); return sequence.cancel; }, [list, sequence]);
  function open(row) {
    run({selected:row, detail:null}, async signal => ({detail:await api.open(row, signal)}));
  }
  function back() {
    sequence.cancel();
    setView(old => ({...old, selected:null, detail:null, busy:false, error:''}));
  }

  const kindLabels = {distribution:t('Distribution settings', '配信設定'), policy:t('Lifecycle policies', 'ライフサイクルポリシー')};
  const noValue = t('Not configured', '未設定');
  const desc = t('Description', '説明');
  const code = value => value ? <code className="resource-identifier">{value}</code> : noValue;
  const detail = view.detail;
  const pane = <SpaceBetween size="m">
    {!!view.error && <Alert type="error" header={t('Could not load Image Builder settings', 'Image Builder の設定を取得できませんでした')}>{view.error}</Alert>}
    {view.busy && <Box role="status">{t('Loading Image Builder settings…', 'Image Builder の設定を読み込み中…')}</Box>}
    {!view.selected && view.rows && <Table ariaLabels={{tableLabel:kindLabels[view.kind]}} trackBy="arn" items={view.rows} columnDefinitions={[
      {id:'name', header:t('Name', '名前'), cell:row => <Button variant="inline-link" onClick={() => open(row)}
        ariaLabel={t('View settings', '設定を表示') + ' ' + row.name}>{row.name}</Button>},
      {id:'arn', header:'ARN', cell:row => code(row.arn)}, {id:'description', header:desc, cell:row => row.description || '—'},
    ]} empty={<Box textAlign="center">{t('No saved definitions in this Region', 'このリージョンに保存済みの設定はありません')}</Box>}/>}
    {detail && <Container header={<Header variant="h2">{detail.name}</Header>}>
      <KeyValuePairs columns={2} items={[
        {label:'ARN', value:code(detail.arn)}, {label:desc, value:detail.description || noValue},
        ...(detail.kind === 'distribution' ? [{label:t('Saved destination Regions', '保存済みの配信先リージョン'),
          value:code(detail.destinationRegions.join(', '))},
          {label:t('AMI name template by destination Region', '配信先リージョン別の AMI 名テンプレート'),
            value:detail.destinations.length ? <ul>{detail.destinations.map(({region, amiName}, index) =>
              <li key={index}>{code(region)}: {amiName === null ? t('Unavailable', '表示できません') : code(amiName)}</li>)}</ul> : noValue},
        ] : [
          {label:t('Saved policy setting', '保存済みのポリシー設定'), value:detail.status || noValue},
          {label:t('Image resource type', 'イメージのリソースタイプ'), value:detail.resourceType || noValue},
          {label:t('Saved execution role', '保存済みの実行ロール'), value:code(detail.executionRole)},
          {label:t('Saved rule summary', '保存済みルールの概要'), value:<ul>{detail.rules.map((rule, index) =>
            <li key={index}>{rule.action} · {rule.type} {rule.value}{rule.unit ? ' ' + rule.unit : ''}
              {rule.retainAtLeast === undefined ? '' : ` · ${t('Retain at least', '最低保持数')}: ${rule.retainAtLeast}`}</li>)}</ul>},
        ]),
      ]}/>
    </Container>}
  </SpaceBetween>;
  return <ContentLayout header={<Header variant="h1" description={`${t('Region', 'リージョン')}: ${region}`} actions={view.selected ?
    <Button onClick={back}>{t('Back to definitions', '設定一覧に戻る')}</Button> :
    <Button disabled={view.busy} onClick={() => list(view.kind)}>{t('Refresh', '更新')}</Button>
  }>EC2 Image Builder</Header>}>
    <SpaceBetween size="l">
      <Alert type="info">{t('Saved local definitions only. The simulator does not build or distribute images or run lifecycle policies.',
        'ローカルに保存された設定のみ表示します。イメージのビルド・配布やライフサイクルポリシーの実行は行いません。')}</Alert>
      <Tabs activeTabId={view.kind} onChange={({detail:{activeTabId}}) => { if (activeTabId !== view.kind) list(activeTabId); }}
        tabs={Object.entries(kindLabels).map(([id, label]) => ({id, label, content:id === view.kind ? pane : null}))}/>
    </SpaceBetween>
  </ContentLayout>;
}
