import React, {useCallback, useLayoutEffect, useMemo, useState} from 'react';
import KinesisStreamRecords from './kinesis-stream-records.jsx';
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
import {KINESIS_DATA_STREAMS_PRODUCT, KINESIS_DATA_STREAMS_VIEW_LIMIT, kinesisDataStreamsAvailable,
  kinesisDataStreamsClient, kinesisDataStreamsReadSequence} from './kinesis-data-streams.mjs';

export default function KinesisDataStreams({request, capabilities, authenticationRequired, region, principal,
  origin = globalThis.location?.origin, scopeKey = null, busy = false, acquireWrite}) {
  const {t} = useLocale();
  if (typeof request !== 'function' || !kinesisDataStreamsAvailable(capabilities, authenticationRequired, region, principal, origin)) {
    return <Alert type="warning" header={t('Data streams unavailable', 'データストリームを表示できません')}>
      {t('Use a normal signed-in local operator session in a supported Region.', '対応リージョンで通常のローカル運営者セッションにサインインしてください。')}
    </Alert>;
  }
  return <DataStreamsPane key={JSON.stringify([origin, principal, region, scopeKey])}
    request={request} capabilities={capabilities} authenticationRequired={authenticationRequired} region={region}
    principal={principal} origin={origin} busy={busy} acquireWrite={acquireWrite}/>;
}
export {KinesisDataStreams};

const initialView = Object.freeze({inventory:null, selected:null, detail:null, busy:true, error:''});

function DataStreamsPane({request, capabilities, authenticationRequired, region, principal, origin, busy, acquireWrite}) {
  const {t} = useLocale();
  const [sequence] = useState(kinesisDataStreamsReadSequence);
  const [snapshot, setSnapshot] = useState(null);
  const api = useMemo(() => kinesisDataStreamsClient({request, capabilities, authenticationRequired, region, principal, origin}),
    [request, capabilities, authenticationRequired, region, principal, origin]);
  // Discard old context immediately, including when the request authority
  // changes without changing the visible Region or principal.
  const view = snapshot?.api === api ? snapshot.view : initialView;
  const update = useCallback(fields => setSnapshot(old => ({api, view:{...(old?.api === api ? old.view : initialView), ...fields}})), [api]);
  const run = useCallback(async (change, read) => {
    const active = sequence.begin();
    update({...change, busy:true, error:''});
    try {
      const result = await read(active.signal);
      if (active.active()) update({...result, busy:false});
    } catch (error) {
      if (active.active()) update({busy:false, error:error.message});
    }
  }, [sequence, update]);
  const list = useCallback(() => run({inventory:null, selected:null, detail:null},
    async signal => ({inventory:await api.list(signal)})), [api, run]);
  useLayoutEffect(() => { list(); return sequence.cancel; }, [list, sequence]);
  function open(row) {
    if (view.busy) return;
    run({selected:row, detail:null}, async signal => ({detail:await api.open(row, signal)}));
  }
  function back() {
    sequence.cancel();
    update({selected:null, detail:null, busy:false, error:''});
  }

  const dataStreams = t('Data streams', 'データストリーム');
  const capacityLabel = t('Capacity mode', 'キャパシティーモード');
  const noValue = t('Not reported', '報告なし');
  const code = value => <code className="resource-identifier">{value}</code>;
  const mode = value => value === 'ON_DEMAND' ? t('On-demand', 'オンデマンド') :
    value === 'PROVISIONED' ? t('Provisioned', 'プロビジョンド') : noValue;
  const inventory = view.inventory, detail = view.detail;
  return <ContentLayout header={<Header variant="h1" description={`${t('Region', 'リージョン')}: ${region}`} actions={view.selected ?
    <Button disabled={busy} onClick={back}>{t('Back to data streams', 'データストリーム一覧に戻る')}</Button> :
    <Button disabled={view.busy} onClick={list}>{t('Refresh', '更新')}</Button>
  }>{KINESIS_DATA_STREAMS_PRODUCT.label}</Header>}>
    <SpaceBetween size="l">
      {!!view.error && <Alert type="error" header={t('Could not load stream configuration', 'ストリーム設定を取得できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Loading stream configuration…', 'ストリーム設定を読み込み中…')}</Box>}
      {!view.selected && inventory && <SpaceBetween size="m">
        {inventory.truncated && <Alert type="warning">{t(
          `Showing the first ${KINESIS_DATA_STREAMS_VIEW_LIMIT} saved streams. This list is not complete.`,
          `最初の${KINESIS_DATA_STREAMS_VIEW_LIMIT}件を表示しています。一覧はすべてのストリームを含んでいません。`)}</Alert>}
        <Table ariaLabels={{tableLabel:dataStreams}} trackBy="arn" items={inventory.rows}
          header={<Header variant="h2" counter={`(${inventory.rows.length})`}>{dataStreams}</Header>} columnDefinitions={[
            {id:'name', header:t('Stream name', 'ストリーム名'), cell:row => <Button variant="inline-link" onClick={() => open(row)}
              ariaLabel={`${t('View stream configuration', 'ストリーム設定を表示')}: ${row.name}`}>{row.name}</Button>},
            {id:'arn', header:'ARN', cell:row => code(row.arn)},
            {id:'mode', header:capacityLabel, cell:row => mode(row.capacityMode)},
          ]} empty={<Box textAlign="center">{t('No saved data streams in this Region', 'このリージョンに保存済みのデータストリームはありません')}</Box>}/>
      </SpaceBetween>}
      {detail && <Container header={<Header variant="h2" description={detail.name}>{t('Configuration', '設定')}</Header>}>
        <KeyValuePairs columns={2} items={[
          {label:'ARN', value:code(detail.arn)},
          {label:capacityLabel, value:mode(detail.capacityMode)},
          {label:t('Data retention period', 'データ保持期間'), value:`${detail.retentionHours} ${t('hours', '時間')}`},
          {label:t('Saved encryption type', '保存済みの暗号化タイプ'), value:detail.encryptionType || noValue},
        ]}/>
      </Container>}
      {detail && inventory?.records && <KinesisStreamRecords key={detail.arn + '|' + detail.createdAtSeconds}
        stream={{StreamARN:detail.arn, EncryptionType:detail.encryptionType}} region={region} request={request}
        busy={busy} write={acquireWrite} t={t}/>}
    </SpaceBetween>
  </ContentLayout>;
}
