import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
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
import {attributeRows, childPath, childRows, cloudDirectoryCall, collectPages, directoryRows, formatTime, latestOnly, parentPath} from './clouddirectory-graph.mjs';

// Directories of the Region and the object graph of the selected directory,
// browsed by path from the root. Every list follows its NextToken. Each
// section keeps its own error, and a load for an earlier selection is
// aborted and never shown.
export default function CloudDirectoryGraph({region, request, t}) {
  const call = useCallback((operation, input, signal) => cloudDirectoryCall(request, region, operation, input, signal), [request, region]);
  const [directories, setDirectories] = useState([]);
  const [published, setPublished] = useState([]);
  const [dirError, setDirError] = useState('');
  const [dirLoading, setDirLoading] = useState(false);
  const [selected, setSelected] = useState('');
  const [schema, setSchema] = useState('');
  const [name, setName] = useState('');
  const [path, setPath] = useState('/');
  const [children, setChildren] = useState([]);
  const [childError, setChildError] = useState('');
  const [childLoading, setChildLoading] = useState(false);
  const [child, setChild] = useState(null);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [writeResult, setWriteResult] = useState(null);
  const [busy, setBusy] = useState(false);
  const dirLoads = useRef(latestOnly());
  const childLoads = useRef(latestOnly());
  const detailLoads = useRef(latestOnly());
  useEffect(() => () => { dirLoads.current.stop(); childLoads.current.stop(); detailLoads.current.stop(); }, []);

  const loadDirectories = useCallback(async () => {
    const load = dirLoads.current.start();
    setDirLoading(true);
    setDirError('');
    try {
      const dirs = await collectPages(token => call('ListDirectories', token ? {NextToken: token} : {}, load.signal), r => r.Directories);
      const schemas = await collectPages(token => call('ListPublishedSchemaArns', token ? {NextToken: token} : {}, load.signal), r => r.SchemaArns);
      if (!load.current()) return;
      setDirectories(directoryRows(dirs.items));
      setPublished(schemas.items);
      if (dirs.truncated || schemas.truncated) setDirError(t('The list is longer than the panel reads.', '一覧が長すぎてすべては読み込めません。'));
    } catch (error) {
      if (load.current()) setDirError(error.message);
    } finally {
      if (load.current()) setDirLoading(false);
    }
  }, [call, t]);
  useEffect(() => { loadDirectories(); }, [loadDirectories]);

  const directory = useMemo(() => directories.find(d => d.arn === selected), [directories, selected]);
  const enabled = directory?.state === 'ENABLED';

  // Children of the current path in the selected directory.
  useEffect(() => {
    setChildren([]);
    setChild(null);
    setDetail(null);
    setChildError('');
    setDetailError('');
    detailLoads.current.stop();
    if (!selected || !enabled) { childLoads.current.stop(); setChildLoading(false); return; }
    const load = childLoads.current.start();
    setChildLoading(true);
    collectPages(token => call('ListObjectChildren', {DirectoryArn: selected, ObjectReference: {Selector: path}, ...(token ? {NextToken: token} : {})}, load.signal), r => r.Children)
      .then(page => { if (load.current()) setChildren(childRows(page.items)); })
      .catch(error => { if (load.current()) setChildError(error.message); })
      .finally(() => { if (load.current()) setChildLoading(false); });
  }, [call, selected, enabled, path]);

  function choose(row) {
    setChild(row);
    setDetail(null);
    setDetailError('');
    if (!row) { detailLoads.current.stop(); return; }
    const load = detailLoads.current.start();
    const reference = {Selector: '$' + row.id};
    Promise.all([
      call('GetObjectInformation', {DirectoryArn: selected, ObjectReference: reference}, load.signal),
      collectPages(token => call('ListObjectAttributes', {DirectoryArn: selected, ObjectReference: reference, ...(token ? {NextToken: token} : {})}, load.signal), r => r.Attributes),
      collectPages(token => call('ListObjectParentPaths', {DirectoryArn: selected, ObjectReference: reference, ...(token ? {NextToken: token} : {})}, load.signal), r => r.PathToObjectIdentifiersList),
    ]).then(([info, attributes, paths]) => {
      if (load.current()) setDetail({id: info.ObjectIdentifier, facets: (info.SchemaFacets ?? []).map(f => f.FacetName), attributes: attributeRows(attributes.items), paths: paths.items.map(p => p.Path)});
    }).catch(error => { if (load.current()) setDetailError(error.message); });
  }

  async function write(label, operation, input) {
    if (busy) return;
    setBusy(true);
    setWriteResult(null);
    try {
      await call(operation, input);
      setWriteResult({type: 'success', message: label});
    } catch (error) {
      setWriteResult({type: 'error', message: error.message});
    } finally {
      setBusy(false);
    }
    await loadDirectories();
  }

  return <Container header={<Header variant="h2" description={t('Directories and their object graph, read through the Cloud Directory API.', 'Cloud Directory API で読み取ったディレクトリとオブジェクトのグラフです。')}>{t('Directories', 'ディレクトリ')}</Header>}>
    <SpaceBetween size="m">
      {dirError && <Alert type="error" header={t('Directories could not be listed', 'ディレクトリを一覧できませんでした')}>{dirError}</Alert>}
      <SelectableTable label={t('Directories', 'ディレクトリ')} rowName={d => d.name}
        variant="embedded" loading={dirLoading} loadingText={t('Loading', '読み込み中')} items={directories} trackBy="arn"
        selectedItems={directories.filter(d => d.arn === selected)}
        onSelectionChange={({detail: change}) => { setSelected(change.selectedItems[0]?.arn ?? ''); setPath('/'); }}
        header={<Header counter={'(' + directories.length + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" disabled={busy || dirLoading} onClick={loadDirectories}>{t('Refresh', '更新')}</Button>
          <Button disabled={busy || !directory || directory.state !== 'ENABLED'} onClick={() => write(t('Directory disabled', 'ディレクトリを無効にしました'), 'DisableDirectory', {DirectoryArn: selected})}>{t('Disable', '無効化')}</Button>
          <Button disabled={busy || !directory || directory.state !== 'DISABLED'} onClick={() => write(t('Directory enabled', 'ディレクトリを有効にしました'), 'EnableDirectory', {DirectoryArn: selected})}>{t('Enable', '有効化')}</Button>
        </SpaceBetween>}>{t('Directories', 'ディレクトリ')}</Header>}
        empty={<Box textAlign="center">{t('No directories', 'ディレクトリがありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: d => d.name, minWidth: 140},
          {id: 'state', header: t('State', '状態'), cell: d => d.state, minWidth: 110},
          {id: 'created', header: t('Created', '作成日時'), cell: d => formatTime(d.created), minWidth: 200},
          {id: 'arn', header: 'ARN', cell: d => d.arn, minWidth: 260}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Published schema', '公開済みスキーマ')}>
          <Select selectedOption={schema ? {value: schema, label: schema} : null} disabled={busy} placeholder={t('Choose a published schema', '公開済みスキーマを選択')}
            options={published.map(arn => ({value: arn, label: arn}))} onChange={({detail: change}) => setSchema(change.selectedOption.value)}/>
        </FormField>
        <FormField label={t('New directory name', '新しいディレクトリ名')}><Input value={name} disabled={busy} onChange={({detail: change}) => setName(change.value)}/></FormField>
        <Button variant="primary" disabled={busy || !schema || !/^[a-zA-Z0-9._-]{1,64}$/.test(name)}
          onClick={() => write(t('Directory created', 'ディレクトリを作成しました'), 'CreateDirectory', {SchemaArn: schema, Name: name}).then(() => setName(''))}>{t('Create directory', 'ディレクトリを作成')}</Button>
      </SpaceBetween>
      {writeResult && <Alert type={writeResult.type}>{writeResult.message}</Alert>}
      {directory && !enabled && <Alert type="info">{t('Only an enabled directory can be read.', '読み取れるのは有効なディレクトリだけです。')}</Alert>}
      {directory && enabled && <SpaceBetween size="s">
        {childError && <Alert type="error" header={t('Children could not be listed', '子オブジェクトを一覧できませんでした')}>{childError}</Alert>}
        <SelectableTable label={t('Objects', 'オブジェクト')} rowName={c => c.link}
          variant="embedded" loading={childLoading} loadingText={t('Loading', '読み込み中')} items={children} trackBy="link"
          selectedItems={children.filter(c => c.link === child?.link)} onSelectionChange={({detail: change}) => choose(change.selectedItems[0] ?? null)}
          header={<Header counter={'(' + children.length + ')'} description={t('Path', 'パス') + ': ' + path} actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={path === '/'} onClick={() => setPath(parentPath(path))}>{t('Up', '上へ')}</Button>
            <Button disabled={!child || !detail} onClick={() => setPath(childPath(path, child.link))}>{t('Open', '開く')}</Button>
          </SpaceBetween>}>{t('Objects', 'オブジェクト')}</Header>}
          empty={<Box textAlign="center">{t('No children', '子オブジェクトがありません')}</Box>}
          columnDefinitions={[
            {id: 'link', header: t('Link name', 'リンク名'), cell: c => c.link, minWidth: 140},
            {id: 'id', header: t('Object identifier', 'オブジェクト ID'), cell: c => c.id, minWidth: 260}]}/>
        {detailError && <Alert type="error" header={t('The object could not be read', 'オブジェクトを読み取れませんでした')}>{detailError}</Alert>}
        {detail && <SpaceBetween size="xs">
          <Box variant="awsui-key-label">{t('Facets', 'ファセット')}</Box><Box>{detail.facets.join(', ') || '-'}</Box>
          <Box variant="awsui-key-label">{t('Paths from the root', 'ルートからのパス')}</Box><Box>{detail.paths.join(', ') || '-'}</Box>
          <Table variant="embedded" items={detail.attributes} trackBy="key" header={<Header counter={'(' + detail.attributes.length + ')'}>{t('Attributes', '属性')}</Header>}
            empty={<Box textAlign="center">{t('No attributes', '属性がありません')}</Box>}
            columnDefinitions={[
              {id: 'facet', header: t('Facet', 'ファセット'), cell: a => a.facet, minWidth: 120},
              {id: 'name', header: t('Name', '名前'), cell: a => a.name, minWidth: 120},
              {id: 'value', header: t('Value', '値'), cell: a => a.value, minWidth: 200}]}/>
        </SpaceBetween>}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
