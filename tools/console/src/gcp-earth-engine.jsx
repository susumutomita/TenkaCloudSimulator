import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {earthEngine, maxSide} from './gcp-earth-engine.mjs';

const parentOf = path => path.slice(0, Math.max(path.lastIndexOf('/'), 0));
const missingOf = band => band.missingData ? band.missingData.values.join(', ') : '—';
const typeOf = ({dataType: {precision, range}}) => precision + (range ? ' ' + range.min + ' – ' + range.max : '');

export default function GCPEarthEngineView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => earthEngine(request, capability), [request, capability]);
  // The page shows a folder, one of two forms for a new asset in it, or an image.
  const [page, setPage] = useState('folder'), [folder, setFolder] = useState(''), [assets, setAssets] = useState([]), [image, setImage] = useState(null);
  const [form, setForm] = useState({}), [result, setResult] = useState(null), [removing, setRemoving] = useState(false);
  const [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError(''); setRemoving(false);
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) show();
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  // open lists a folder after the change that comes first.
  const open = (path, first) => perform(async signal => {
    await first?.(signal);
    const found = await api.list(path, signal);
    return () => { setAssets(found); setFolder(path); setPage('folder'); setImage(null); setResult(null); };
  });
  const show = (path, first) => perform(async signal => {
    await first?.(signal);
    const found = await api.get(path, signal), size = found.bands[0].grid.dimensions, names = found.bands.map(band => band.id);
    return () => {
      setImage(found); setResult(null); setPage('image');
      setForm({column: '0', row: '0', width: String(Math.min(size.width, 8)), height: String(Math.min(size.height, 8)), band: names[0], first: names[0], second: names[1] || names[0]});
    };
  });
  useEffect(() => { setAssets([]); setImage(null); open(''); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(() => open('')), [shell, api]);

  const inFolder = name => (folder ? folder + '/' : '') + name;
  const begin = (next, values) => { setForm(values); setError(''); setRemoving(false); setPage(next); };
  const change = (key, value) => setForm(current => ({...current, [key]: value}));
  const field = (key, label, description, type) => <FormField label={label} description={description} controlId={'gcp-earth-engine-' + key}>
    <Input value={form[key]} type={type} disabled={loading} spellcheck={false} onChange={event => change(key, event.detail.value)}/></FormField>;
  const choice = (key, label) => <FormField label={label} controlId={'gcp-earth-engine-' + key}>
    <Select selectedOption={{value: form[key], label: form[key]}} options={image.bands.map(({id}) => ({value: id, label: id}))} disabled={loading}
      onChange={event => change(key, event.detail.selectedOption.value)}/></FormField>;
  const path = image && api.pathOf(image), grid = image?.bands[0].grid;
  const back = <Button formAction="none" disabled={loading} onClick={() => open(page === 'image' ? parentOf(path) : folder)}>{t('Back to assets', 'アセット一覧に戻る')}</Button>;
  const removal = (question, name) => removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(false)} header={question}
    action={<Button disabled={loading} onClick={() => open(parentOf(name), signal => api.remove(name, signal))}>{t('Confirm deletion', '削除を確認')}</Button>}>{name}</Alert>;
  const region = {column: Number(form.column), row: Number(form.row), width: Number(form.width), height: Number(form.height)};
  const fits = image && page === 'image' && Object.values(region).every(Number.isInteger) && region.column >= 0 && region.row >= 0
    && region.width >= 1 && region.height >= 1 && region.width <= maxSide && region.height <= maxSide
    && region.column + region.width <= grid.dimensions.width && region.row + region.height <= grid.dimensions.height;
  const read = bands => perform(async signal => {
    const found = await api.read(image, bands, region, signal);
    return () => setResult(found);
  });
  const create = (label, submit, ready, fields) => <form onSubmit={event => { event.preventDefault(); submit(); }}>
    <Form actions={<SpaceBetween direction="horizontal" size="s">{back}<Button variant="primary" formAction="submit" loading={loading} disabled={!ready}>{label}</Button></SpaceBetween>}>
      <Container header={<Header variant="h2" description={folder || t('Top level', '最上位')}>{label}</Header>}><SpaceBetween size="m">{fields}</SpaceBetween></Container>
    </Form></form>;

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('Images are the pixels of GeoTIFF objects in the simulated Cloud Storage of this project. There is no public data catalog and no map.', '画像は、このプロジェクトのシミュレーター上の Cloud Storage にある GeoTIFF オブジェクトのピクセルです。公開データカタログと地図はありません。')}>
    {page === 'image' ? path : page === 'create-folder' ? t('Create folder', 'フォルダを作成') : page === 'import' ? t('Import image', '画像をインポート') : folder || t('Assets', 'アセット')}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {page === 'folder' && <SpaceBetween size="l">
        {removal(t('Delete this empty folder?', 'この空のフォルダを削除しますか？'), folder)}
        <Table items={assets} trackBy="name" loading={loading} loadingText={t('Loading assets', 'アセットを読み込み中')} columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => item.type === 'FOLDER' ? open(api.pathOf(item)) : show(api.pathOf(item))}>{api.pathOf(item).slice(inFolder('').length)}</Button>},
          {id: 'type', header: t('Type', '種類'), cell: item => item.type === 'FOLDER' ? t('Folder', 'フォルダ') : t('Image', '画像')}]}
          header={<Header variant="h2" counter={'(' + assets.length + ')'} actions={<SpaceBetween direction="horizontal" size="s">
            {folder && <Button disabled={loading} onClick={() => open(parentOf(folder))}>{t('Up one level', '1 つ上の階層へ')}</Button>}
            {folder && <Button disabled={loading || assets.length > 0} onClick={() => setRemoving(true)}>{t('Delete folder', 'フォルダを削除')}</Button>}
            <Button iconName="refresh" disabled={loading} onClick={() => open(folder)}>{t('Refresh', '更新')}</Button>
            <Button disabled={loading} onClick={() => begin('create-folder', {name: ''})}>{t('Create folder', 'フォルダを作成')}</Button>
            <Button variant="primary" disabled={loading} onClick={() => begin('import', {name: '', uri: 'gs://', bands: ''})}>{t('Import image', '画像をインポート')}</Button></SpaceBetween>}>{t('Assets', 'アセット')}</Header>}
          empty={<Box textAlign="center">{t('This folder has no assets.', 'このフォルダにアセットはありません。')}</Box>}/>
      </SpaceBetween>}
      {page === 'create-folder' && create(t('Create folder', 'フォルダを作成'), () => open(folder, signal => api.createFolder(inFolder(form.name), signal)), form.name,
        field('name', t('Name', '名前'), t('Letters, digits, hyphens and underscores.', '英数字、ハイフン、アンダースコアを使用できます。')))}
      {page === 'import' && create(t('Import image', '画像をインポート'), () => show(inFolder(form.name), signal => api.importImage({...form, path: inFolder(form.name)}, signal)), form.name, <SpaceBetween size="m">
        {field('name', t('Name', '名前'), t('Letters, digits, hyphens and underscores.', '英数字、ハイフン、アンダースコアを使用できます。'))}
        {field('uri', t('GeoTIFF object in Cloud Storage', 'Cloud Storage の GeoTIFF オブジェクト'), t('gs://BUCKET/OBJECT. The file must be uncompressed and stored in strips.', 'gs://バケット/オブジェクト。非圧縮のストリップ形式のファイルだけを読み取れます。'))}
        {field('bands', t('Band names (optional)', 'バンド名（省略可）'), t('In the order of the file, separated by commas. Without names all bands are read as b1, b2 and so on.', 'ファイル内の順序で、カンマで区切ります。省略すると、すべてのバンドを b1、b2 などの名前で読み取ります。'))}
      </SpaceBetween>)}
      {page === 'image' && <SpaceBetween size="l">
        <SpaceBetween direction="horizontal" size="s">{back}<Button disabled={loading} onClick={() => setRemoving(true)}>{t('Delete image', '画像を削除')}</Button></SpaceBetween>
        {removal(t('Delete this image with its pixels?', 'この画像をピクセルとともに削除しますか？'), path)}
        <Container><KeyValuePairs columns={3} items={[
          {label: t('Coordinate reference system', '座標参照系'), value: grid.crsCode},
          {label: t('Width × height in pixels', '幅 × 高さ（ピクセル）'), value: grid.dimensions.width + ' × ' + grid.dimensions.height},
          {label: t('Pixel size in units of the system', 'ピクセルの大きさ（座標参照系の単位）'), value: grid.affineTransform.scaleX + ' × ' + -grid.affineTransform.scaleY},
          {label: t('Upper left corner', '左上の座標'), value: grid.affineTransform.translateX + ', ' + grid.affineTransform.translateY},
          {label: t('Stored bytes', '保存バイト数'), value: image.sizeBytes}, {label: t('Updated', '更新日時'), value: image.updateTime}]}/></Container>
        <Table items={image.bands} trackBy="id" header={<Header variant="h2" counter={'(' + image.bands.length + ')'}>{t('Bands', 'バンド')}</Header>} columnDefinitions={[
          {id: 'id', header: t('Name', '名前'), minWidth: 180, cell: item => item.id}, {id: 'type', header: t('Data type', 'データ型'), minWidth: 180, cell: typeOf},
          {id: 'missing', header: t('No-data values', '欠損値'), cell: missingOf}]}/>
        <Container header={<Header variant="h2" description={t('Columns and rows count from 0 at the upper left corner. A region has at most ' + maxSide + ' of each.', '列と行は左上を 0 として数えます。領域はそれぞれ最大 ' + maxSide + ' です。')}>{t('Values of a region', '領域の値')}</Header>}>
          <SpaceBetween size="m">
            <ColumnLayout columns={4}>
              {field('column', t('First column', '最初の列'), undefined, 'number')}{field('row', t('First row', '最初の行'), undefined, 'number')}
              {field('width', t('Columns', '列数'), undefined, 'number')}{field('height', t('Rows', '行数'), undefined, 'number')}
            </ColumnLayout>
            {!fits && <Box color="text-status-error">{t('The region must lie in the image.', '領域は画像の範囲内で指定してください。')}</Box>}
            <ColumnLayout columns={2}>
              <SpaceBetween size="s">{choice('band', t('Band', 'バンド'))}
                <Button disabled={loading || !fits} onClick={() => read([form.band])}>{t('Read band', 'バンドを読み取る')}</Button></SpaceBetween>
              {image.bands.length > 1 && <SpaceBetween size="s">{choice('first', t('First band of the index', '指数の 1 番目のバンド'))}{choice('second', t('Second band of the index', '指数の 2 番目のバンド'))}
                <Button disabled={loading || !fits || form.first === form.second} onClick={() => read([form.first, form.second])}>{t('Compute normalized difference', '正規化差分を計算')}</Button></SpaceBetween>}
            </ColumnLayout>
          </SpaceBetween>
        </Container>
        {result && <SpaceBetween size="l">
          <Container header={<Header variant="h2" description={t('Computed by reduceRegion without masked pixels.', 'マスクされたピクセルを除き、reduceRegion で計算した値です。')}>{result.bands.length === 1 ? result.band : '(' + result.bands.join(' − ') + ') / (' + result.bands.join(' + ') + ')'}</Header>}>
            <KeyValuePairs columns={4} items={result.statistics.map(({name, value}) => ({label: name, value: value ?? t('No valid pixel', '有効なピクセルなし')}))}/></Container>
          <Table items={result.rows.map((cells, index) => ({index: result.region.row + index, cells}))} trackBy="index" header={<Header variant="h2" description={t('A masked pixel appears as 0, as in the NPY file of the API.', 'マスクされたピクセルは、API の NPY ファイルと同じく 0 と表示します。')}>{t('Pixels', 'ピクセル')}</Header>}
            columnDefinitions={[{id: 'row', header: t('Row', '行'), isRowHeader: true, cell: item => item.index},
              ...result.rows[0].map((_, index) => ({id: 'c' + index, header: String(result.region.column + index), minWidth: 90, cell: item => String(item.cells[index])}))]}/>
        </SpaceBetween>}
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
