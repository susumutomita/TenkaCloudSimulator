import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {swAssetDetail, swAssetRows, swLatestLoader, swListAll, swModelRows, swStatusType} from './sitewise-assets.mjs';

// useSection keeps one section's rows, error and in-flight request apart from
// every other section: a newer load aborts the older one, and an older
// response never replaces a newer one.
function useSection() {
  const [state, setState] = useState({value: null, error: '', loading: false});
  const loader = useRef(null);
  if (!loader.current) loader.current = swLatestLoader();
  useEffect(() => () => loader.current.abort(), []);
  const load = work => {
    setState({value: null, error: '', loading: true});
    return loader.current.run(work, value => setState({value, error: '', loading: false}),
      error => setState({value: null, error: error.message, loading: false}));
  };
  const clear = () => {loader.current.abort(); setState({value: null, error: '', loading: false});};
  return [state, load, clear];
}

export default function SiteWiseAssets({region, request}) {
  const {t} = useLocale();
  const [models, loadModels] = useSection();
  const [assets, loadAssets, clearAssets] = useSection();
  const [detail, loadDetail, clearDetail] = useSection();
  const [model, setModel] = useState([]);
  const [asset, setAsset] = useState([]);
  const refresh = () => {
    setModel([]); setAsset([]); clearAssets(); clearDetail();
    loadModels(async signal => swModelRows(await swListAll(request, region, '/asset-models', 'assetModelSummaries', signal)));
  };
  useEffect(() => {refresh();}, [region]);
  const chooseModel = items => {
    setModel(items); setAsset([]); clearDetail();
    if (!items[0]) {clearAssets(); return;}
    const id = items[0].id;
    loadAssets(async signal => swAssetRows(await swListAll(request, region, '/assets?assetModelId=' + encodeURIComponent(id), 'assetSummaries', signal)));
  };
  const chooseAsset = items => {
    setAsset(items);
    if (!items[0]) {clearDetail(); return;}
    const id = items[0].id;
    loadDetail(signal => swAssetDetail(request, region, id, signal));
  };
  const status = r => <StatusIndicator type={swStatusType(r.status)}>{r.status}</StatusIndicator>;
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('AWS IoT SiteWise assets', 'AWS IoT SiteWise のアセット')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('Asset models, assets and ingested property values are stored locally. No gateway, formula or other AWS service is involved.',
        'アセットモデル、アセット、取り込んだプロパティ値をローカルに保存します。ゲートウェイ、数式、他の AWS サービスは使いません。')}</Box>
      <SelectableTable label={t('Asset models', 'アセットモデル')} rowName={r => r.name}
        items={models.value || []} trackBy="id" selectedItems={model} onSelectionChange={e => chooseModel(e.detail.selectedItems)}
        loading={models.loading} loadingText={t('Loading asset models', 'アセットモデルを読み込み中')}
        header={<Header counter={'(' + (models.value || []).length + ')'}>{t('Asset models', 'アセットモデル')}</Header>}
        empty={<Box textAlign="center">{t('No asset models in this Region', 'このリージョンにアセットモデルはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: r => r.name},
          {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: status},
          {id: 'id', header: 'ID', minWidth: 300, cell: r => r.id}]}/>
      {models.error && <Alert type="error" header={t('Asset models could not be read', 'アセットモデルを読み込めませんでした')}>{models.error}</Alert>}
      {model[0] && <SelectableTable label={t('Assets of ', 'アセット: ') + model[0].name} rowName={r => r.name + ' ' + r.id}
        items={assets.value || []} trackBy="id" selectedItems={asset} onSelectionChange={e => chooseAsset(e.detail.selectedItems)}
        loading={assets.loading} loadingText={t('Loading assets', 'アセットを読み込み中')}
        header={<Header counter={'(' + (assets.value || []).length + ')'}>{t('Assets of ', 'アセット: ') + model[0].name}</Header>}
        empty={<Box textAlign="center">{t('No assets of this model', 'このモデルのアセットはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: r => r.name},
          {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: status},
          {id: 'id', header: 'ID', minWidth: 300, cell: r => r.id}]}/>}
      {assets.error && <Alert type="error" header={t('Assets could not be read', 'アセットを読み込めませんでした')}>{assets.error}</Alert>}
      {asset[0] && <Table items={detail.value?.rows || []} trackBy="id" loading={detail.loading} loadingText={t('Loading property values', 'プロパティ値を読み込み中')}
        header={<Header>{t('Current values of ', '現在値: ') + asset[0].name}</Header>}
        empty={<Box textAlign="center">{t('No properties', 'プロパティはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Property', 'プロパティ'), minWidth: 160, cell: r => r.name},
          {id: 'type', header: t('Data type', 'データ型'), minWidth: 110, cell: r => r.dataType},
          {id: 'value', header: t('Value', '値'), minWidth: 140, cell: r => r.value ? r.value + (r.unit ? ' ' + r.unit : '') : t('No value', '値なし')},
          {id: 'quality', header: t('Quality', '品質'), minWidth: 110, cell: r => r.quality},
          {id: 'time', header: t('Timestamp', 'タイムスタンプ'), minWidth: 220, cell: r => r.time}]}/>}
      {detail.error && <Alert type="error" header={t('The asset could not be read', 'アセットを読み込めませんでした')}>{detail.error}</Alert>}
    </SpaceBetween>
  </Container>;
}
