import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {dashboardDetail, ingestionResult, ingestionsPath, loadSections, publishVersion, qsPages, refreshDataSet, selectionLoader} from './quicksight-panel.mjs';

// Data sources, datasets with their SPICE ingestions, and dashboards with
// their versions and permissions. Each section keeps its own error.
export default function QuickSightPanel({region, request, account, t}) {
  const [sources, setSources] = useState(null);
  const [sets, setSets] = useState(null);
  const [dashboards, setDashboards] = useState(null);
  const [listErrors, setListErrors] = useState({});
  const [set, setSet] = useState(null);
  const [ingestions, setIngestions] = useState(null);
  const [setError, setSetError] = useState(null);
  const [board, setBoard] = useState(null);
  const [detail, setDetail] = useState(null);
  const [boardError, setBoardError] = useState(null);
  const [busy, setBusy] = useState(false);
  const [setNotice, setSetNotice] = useState(null);
  const [boardNotice, setBoardNotice] = useState(null);
  const lists = useRef(null);
  const ingestionLoader = useMemo(() => selectionLoader(
    (id, signal) => qsPages(request, region, account, ingestionsPath(id), 'Ingestions', signal),
    (id, value, error) => {setSet(id); setIngestions(value); setSetError(error ? error.message : null);}), [request, region, account]);
  const dashboardLoader = useMemo(() => selectionLoader(
    (id, signal) => dashboardDetail(request, region, account, id, signal),
    (id, value, error) => {setBoard(id); setDetail(value); setBoardError(error ? error.message : null);}), [request, region, account]);
  const loadLists = useCallback(async () => {
    lists.current?.abort();
    const controller = new AbortController();
    lists.current = controller;
    const result = await loadSections({
      sources: () => qsPages(request, region, account, '/data-sources', 'DataSources', controller.signal),
      sets: () => qsPages(request, region, account, '/data-sets', 'DataSetSummaries', controller.signal),
      dashboards: () => qsPages(request, region, account, '/dashboards', 'DashboardSummaryList', controller.signal)});
    if (lists.current !== controller || controller.signal.aborted) return;
    setSources(result.sources.items); setSets(result.sets.items); setDashboards(result.dashboards.items);
    setListErrors({sources: result.sources.error, sets: result.sets.error, dashboards: result.dashboards.error});
  }, [request, region, account]);
  useEffect(() => {
    loadLists();
    return () => {lists.current?.abort(); ingestionLoader.stop(); dashboardLoader.stop();};
  }, [loadLists, ingestionLoader, dashboardLoader]);
  const refresh = async () => {
    const id = ingestionLoader.key;
    if (!id || busy) return;
    setBusy(true); setSetNotice(null);
    try {
      await refreshDataSet(request, region, account, id);
      setSetNotice({type: 'success', message: t('Refresh recorded for ', '更新を記録しました: ') + id});
      if (ingestionLoader.key === id) await ingestionLoader.select(id);
    } catch (error) {
      setSetNotice({type: 'error', message: error.message});
    } finally {setBusy(false);}
  };
  const publish = async version => {
    const id = dashboardLoader.key;
    if (!id || busy) return;
    setBusy(true); setBoardNotice(null);
    try {
      await publishVersion(request, region, account, id, version);
      setBoardNotice({type: 'success', message: t('Published version ', '公開したバージョン: ') + version});
      await loadLists();
      if (dashboardLoader.key === id) await dashboardLoader.select(id);
    } catch (error) {
      setBoardNotice({type: 'error', message: error.message});
    } finally {setBusy(false);}
  };
  const published = dashboards?.find(item => item.DashboardId === board)?.PublishedVersionNumber;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={sources ? '(' + sources.length + ')' : undefined}
      description={t('Amazon S3 manifests in the native S3 store. No other engine is embedded.', 'ネイティブ S3 ストアの Amazon S3 マニフェストです。他のエンジンは組み込まれていません。')}>
      {t('Data sources', 'データソース')}</Header>}>
      {listErrors.sources && <Alert type="error">{listErrors.sources}</Alert>}
      <Table items={sources || []} loading={sources === null && !listErrors.sources} trackBy="DataSourceId" variant="embedded"
        empty={t('No data sources', 'データソースはありません')}
        columnDefinitions={[{id: 'id', header: 'ID', minWidth: 140, cell: item => item.DataSourceId},
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.Name},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 80, cell: item => item.Type}]}/>
    </Container>
    <Container header={<Header variant="h2" counter={sets ? '(' + sets.length + ')' : undefined}
      actions={<Button disabled={busy || !set} onClick={refresh}>{t('Refresh dataset', 'データセットを更新')}</Button>}
      description={t('SPICE imports count the rows of the CSV or TSV files; no row values are kept.', 'SPICE インポートは CSV/TSV ファイルの行数を数えます。行の値は保持しません。')}>
      {t('Datasets', 'データセット')}</Header>}>
      <SpaceBetween size="m">
        {listErrors.sets && <Alert type="error">{listErrors.sets}</Alert>}
        <SelectableTable label={t('Datasets', 'データセット')} rowName={item => item.Name + ' ' + item.DataSetId}
          items={sets || []} loading={sets === null && !listErrors.sets} trackBy="DataSetId" variant="embedded"
          selectedItems={(sets || []).filter(item => item.DataSetId === set)} onSelectionChange={e => ingestionLoader.select(e.detail.selectedItems[0]?.DataSetId ?? null)}
          empty={t('No datasets', 'データセットはありません')}
          columnDefinitions={[{id: 'id', header: 'ID', minWidth: 140, cell: item => item.DataSetId},
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: item => item.Name},
            {id: 'mode', header: t('Import mode', 'インポートモード'), minWidth: 110, cell: item => item.ImportMode}]}/>
        {setError && <Alert type="error">{setError}</Alert>}
        {setNotice && <Alert type={setNotice.type}>{setNotice.message}</Alert>}
        {set && <Table items={ingestions || []} loading={ingestions === null && !setError} trackBy="IngestionId" variant="embedded"
          header={<Header variant="h3">{t('Ingestions of ', 'インジェスト: ')}{set}</Header>} empty={t('No ingestions', 'インジェストはありません')}
          columnDefinitions={[{id: 'id', header: 'ID', minWidth: 160, cell: item => item.IngestionId},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: item => item.IngestionStatus},
            {id: 'type', header: t('Request type', 'リクエスト種別'), minWidth: 140, cell: item => item.RequestType},
            {id: 'rows', header: t('Result', '結果'), minWidth: 200, cell: ingestionResult}]}/>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" counter={dashboards ? '(' + dashboards.length + ')' : undefined}
      description={t('Definitions are stored and checked against their datasets; nothing is rendered.', '定義はデータセットに対して検証して保存されます。描画は行いません。')}>
      {t('Dashboards', 'ダッシュボード')}</Header>}>
      <SpaceBetween size="m">
        {listErrors.dashboards && <Alert type="error">{listErrors.dashboards}</Alert>}
        <SelectableTable label={t('Dashboards', 'ダッシュボード')} rowName={item => item.Name + ' ' + item.DashboardId}
          items={dashboards || []} loading={dashboards === null && !listErrors.dashboards} trackBy="DashboardId" variant="embedded"
          selectedItems={(dashboards || []).filter(item => item.DashboardId === board)} onSelectionChange={e => dashboardLoader.select(e.detail.selectedItems[0]?.DashboardId ?? null)}
          empty={t('No dashboards', 'ダッシュボードはありません')}
          columnDefinitions={[{id: 'id', header: 'ID', minWidth: 140, cell: item => item.DashboardId},
            {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.Name},
            {id: 'published', header: t('Published version', '公開バージョン'), minWidth: 130, cell: item => item.PublishedVersionNumber}]}/>
        {boardError && <Alert type="error">{boardError}</Alert>}
        {boardNotice && <Alert type={boardNotice.type}>{boardNotice.message}</Alert>}
        {board && <Table items={detail?.versions || []} loading={detail === null && !boardError} trackBy="VersionNumber" variant="embedded"
          header={<Header variant="h3">{t('Versions of ', 'バージョン: ')}{board}</Header>} empty={t('No versions', 'バージョンはありません')}
          columnDefinitions={[{id: 'version', header: t('Version', 'バージョン'), minWidth: 90, cell: item => item.VersionNumber},
            {id: 'description', header: t('Description', '説明'), minWidth: 160, cell: item => item.Description ?? '-'},
            {id: 'publish', header: t('Publish', '公開'), minWidth: 120, cell: item => item.VersionNumber === published ? t('Published', '公開中') :
              <Button variant="inline-link" disabled={busy} onClick={() => publish(item.VersionNumber)}>{t('Publish', '公開')}</Button>}]}/>}
        {board && detail && <Table items={detail.permissions} trackBy="Principal" variant="embedded"
          header={<Header variant="h3">{t('Shared with', '共有先')}</Header>} empty={t('Not shared', '共有されていません')}
          columnDefinitions={[{id: 'principal', header: t('Principal', 'プリンシパル'), minWidth: 260, cell: item => item.Principal},
            {id: 'actions', header: t('Actions', 'アクション'), minWidth: 260, cell: item => item.Actions.join(', ')}]}/>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
