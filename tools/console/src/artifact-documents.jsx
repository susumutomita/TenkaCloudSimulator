import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {call, detailPairs, hasNext, latest, loadPage, metadataPath} from './artifact-documents.mjs';

const exact = value => value ? <code style={{overflowWrap: 'anywhere'}}>{value}</code> : '-';

// One paged, read-only list. It keeps its own rows, tokens, error and request
// turn, so a failure here is never hidden by the other list or by the detail.
function usePagedList(request, kind) {
  const [state, setState] = useState({rows: [], tokens: [], index: 0, loading: true, error: ''});
  const turns = useRef(null);
  if (!turns.current) turns.current = latest();
  async function show(index, tokens) {
    const turn = turns.current.begin();
    setState(previous => ({...previous, loading: true, error: ''}));
    try {
      const page = await loadPage(request, kind, tokens, index, turn.signal);
      if (turn.isCurrent()) setState({rows: page.rows, tokens: page.tokens, index: page.index, loading: false, error: ''});
    } catch (cause) {
      if (turn.isCurrent()) setState(previous => ({...previous, loading: false, error: cause.message}));
    }
  }
  useEffect(() => {show(0, []); return () => turns.current.cancel();}, [request]);
  return {...state, refresh: () => show(0, []), next: () => show(state.index + 1, state.tokens), previous: () => show(state.index - 1, state.tokens)};
}

function Pager({list, t}) {
  return <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={list.loading || list.index === 0} onClick={list.previous}>{t('Previous page', '前のページ')}</Button>
    <Box padding={{top: 'xxs'}}>{t('Page', 'ページ')} {list.index + 1}</Box>
    <Button disabled={list.loading || !hasNext(list.tokens, list.index)} onClick={list.next}>{t('Next page', '次のページ')}</Button>
    <Button disabled={list.loading} onClick={list.refresh}>{t('Refresh', '更新')}</Button>
  </SpaceBetween>;
}

// Reports and customer agreements of the operator-supplied synthetic file,
// read through ListReports, GetReportMetadata and ListCustomerAgreements.
export default function ArtifactDocuments({request}) {
  const {t} = useLocale();
  const reports = usePagedList(request, 'reports');
  const agreements = usePagedList(request, 'customerAgreements');
  const [selected, setSelected] = useState(null);
  const [detail, setDetail] = useState({pairs: null, loading: false, error: ''});
  const detailTurns = useRef(null);
  if (!detailTurns.current) detailTurns.current = latest();
  useEffect(() => () => detailTurns.current.cancel(), []);

  // Choosing a report aborts the load of the one chosen before it and clears
  // that report's detail at once, so the view never mixes two reports.
  async function choose(row) {
    const turn = detailTurns.current.begin();
    setSelected(row); setDetail({pairs: null, loading: true, error: ''});
    try {
      const pairs = detailPairs(await call(request, metadataPath(row.id, row.version), turn.signal));
      if (turn.isCurrent()) setDetail({pairs, loading: false, error: ''});
    } catch (cause) {
      if (turn.isCurrent()) setDetail({pairs: null, loading: false, error: cause.message});
    }
  }
  function turnPage(move) {
    detailTurns.current.cancel(); setSelected(null); setDetail({pairs: null, loading: false, error: ''});
    move();
  }
  const paged = {...reports, next: () => turnPage(reports.next), previous: () => turnPage(reports.previous), refresh: () => turnPage(reports.refresh)};
  return <SpaceBetween size="m">
    <Alert type="info">{t('Reports and customer agreements come only from the JSON file the operator named with --artifact-documents-file. Every record is operator-supplied synthetic data, not an AWS compliance report or an agreement with AWS. Terms and report documents exist only when that file supplies them: GetTermForReport returns a term token and a local URL of the terms, and GetReport takes that token and returns a local URL of the report document.',
      'レポートとカスタマー契約は、運用者が --artifact-documents-file で指定した JSON ファイルだけから読み込まれます。すべて運用者が用意した合成データであり、AWS のコンプライアンスレポートや AWS との契約ではありません。条項とレポート本文は、そのファイルに含まれる場合だけ取得できます。GetTermForReport は条項トークンと条項のローカル URL を、GetReport はそのトークンを受け取ってレポート本文のローカル URL を返します。')}</Alert>
    <Container header={<Header variant="h2" actions={<Pager list={paged} t={t}/>}>{t('Reports', 'レポート')}</Header>}>
      <SpaceBetween size="m">
        {reports.error && <Alert type="error" header={t('The report list could not be loaded', 'レポート一覧を読み込めませんでした')}>{reports.error}</Alert>}
        <SelectableTable label={t('Report selection', 'レポートの選択')} rowName={row => row.id} items={reports.rows} trackBy="id" variant="embedded" loading={reports.loading}
          loadingText={t('Loading reports', 'レポートを読み込み中')}
          selectedItems={selected ? reports.rows.filter(row => row.id === selected.id) : []}
          onSelectionChange={({detail: change}) => change.selectedItems[0] && choose(change.selectedItems[0])}
          empty={<Box textAlign="center">{t('The operator file holds no report', '運用者のファイルにレポートはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), cell: row => row.name || '-', minWidth: 200, isRowHeader: true},
            {id: 'id', header: t('Report ID', 'レポート ID'), cell: row => exact(row.id), minWidth: 230},
            {id: 'version', header: t('Version', 'バージョン'), cell: row => row.version ?? '-', minWidth: 110},
            {id: 'state', header: t('State', '状態'), cell: row => row.state || '-', minWidth: 130},
            {id: 'category', header: t('Category', 'カテゴリ'), cell: row => row.category || '-', minWidth: 140},
            {id: 'series', header: t('Series', 'シリーズ'), cell: row => row.series || '-', minWidth: 140},
            {id: 'period', header: t('Period', '対象期間'), cell: row => row.periodStart || row.periodEnd ? (row.periodStart || '-') + ' / ' + (row.periodEnd || '-') : '-', minWidth: 260}]}/>
        {selected && <Container header={<Header variant="h3">{t('Report metadata', 'レポートのメタデータ')}: {selected.id}</Header>}>
          {detail.loading && <StatusIndicator type="loading">{t('Loading metadata', 'メタデータを読み込み中')}</StatusIndicator>}
          {detail.error && <Alert type="error" header={t('The report metadata could not be loaded', 'レポートのメタデータを読み込めませんでした')}>{detail.error}</Alert>}
          {detail.pairs && <KeyValuePairs columns={2} items={detail.pairs.map(pair => ({label: pair.label, value: exact(pair.value)}))}/>}
        </Container>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" actions={<Pager list={agreements} t={t}/>}
      description={t('Active customer agreements listed by ListCustomerAgreements. Accepting and terminating an agreement are not available.',
        'ListCustomerAgreements が返す有効なカスタマー契約です。契約の承諾と終了は利用できません。')}>{t('Customer agreements', 'カスタマー契約')}</Header>}>
      <SpaceBetween size="m">
        {agreements.error && <Alert type="error" header={t('The customer agreement list could not be loaded', 'カスタマー契約一覧を読み込めませんでした')}>{agreements.error}</Alert>}
        <Table items={agreements.rows} trackBy="id" variant="embedded" loading={agreements.loading}
          loadingText={t('Loading customer agreements', 'カスタマー契約を読み込み中')}
          empty={<Box textAlign="center">{t('The operator file holds no customer agreement', '運用者のファイルにカスタマー契約はありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), cell: row => row.name || '-', minWidth: 200, isRowHeader: true},
            {id: 'id', header: t('Customer agreement ID', 'カスタマー契約 ID'), cell: row => exact(row.id), minWidth: 330},
            {id: 'state', header: t('State', '状態'), cell: row => row.state || '-', minWidth: 110},
            {id: 'type', header: t('Type', '種類'), cell: row => row.type || '-', minWidth: 110},
            {id: 'start', header: t('Effective from', '発効日時'), cell: row => row.effectiveStart || '-', minWidth: 230},
            {id: 'arn', header: 'ARN', cell: row => exact(row.arn), minWidth: 300}]}/>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
