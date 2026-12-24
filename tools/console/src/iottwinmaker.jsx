import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Badge from '@cloudscape-design/components/badge';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {collectPages, componentRows, componentTypesPath, entitiesPath, entityPath, errorText, latestOnly, pageBody, pageSize, parseBody, propertyRows, serviceRequest, storePageToken} from './iottwinmaker.mjs';

// Entities, their components and static property values, and the component types of one workspace.
export default function TwinMakerEntities({region, request}) {
  const {t} = useLocale();
  const [workspaces, setWorkspaces] = useState([]);
  const [workspacesError, setWorkspacesError] = useState('');
  const [workspace, setWorkspace] = useState('');
  const [entities, setEntities] = useState([]);
  const [tokens, setTokens] = useState([undefined]);
  const [page, setPage] = useState(0);
  const [entitiesError, setEntitiesError] = useState('');
  const [types, setTypes] = useState([]);
  const [typesNote, setTypesNote] = useState('');
  const [typesError, setTypesError] = useState('');
  const [chosen, setChosen] = useState([]);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [loading, setLoading] = useState({workspaces: false, entities: false, types: false, detail: false});
  const loaders = useRef({workspaces: latestOnly(), entities: latestOnly(), types: latestOnly(), detail: latestOnly()});
  useEffect(() => () => Object.values(loaders.current).forEach(loader => loader.stop()), []);

  const call = useCallback(async (path, signal, method, body) => {
    const {path: target, options} = serviceRequest(path, region, method, body);
    const response = await request(target, {...options, signal});
    const parsed = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, parsed));
    return parsed;
  }, [request, region]);

  // Each section owns its loader, its error and its busy flag; a later load drops an earlier one's result.
  async function load(section, work, onError) {
    const {signal, live} = loaders.current[section].start();
    setLoading(value => ({...value, [section]: true}));
    try {
      await work(signal, live);
    } catch (error) {
      if (live() && error.name !== 'AbortError') onError(error.message);
    } finally {
      if (live()) setLoading(value => ({...value, [section]: false}));
    }
  }

  const loadWorkspaces = () => load('workspaces', async (signal, live) => {
    const {pages} = await collectPages(token => call('/workspaces-list', signal, 'POST', pageBody(200, token)));
    if (!live()) return;
    setWorkspacesError('');
    setWorkspaces(pages.flatMap(p => p.workspaceSummaries || []).map(w => w.workspaceId));
  }, setWorkspacesError);

  const loadEntities = (name, index, pageTokens) => load('entities', async (signal, live) => {
    const body = await call(entitiesPath(name), signal, 'POST', pageBody(pageSize, pageTokens[index]));
    if (!live()) return;
    setEntitiesError('');
    setEntities(body.entitySummaries || []);
    setTokens(storePageToken(pageTokens, index, body.nextToken));
    setPage(index);
  }, message => {setEntitiesError(message); setEntities([]);});

  const loadTypes = name => load('types', async (signal, live) => {
    const {pages, truncated} = await collectPages(token => call(componentTypesPath(name), signal, 'POST', pageBody(200, token)));
    if (!live()) return;
    setTypesError('');
    setTypes(pages.flatMap(p => p.componentTypeSummaries || []));
    setTypesNote(truncated ? t('More component types exist than are shown.', '表示しきれない数のコンポーネントタイプがあります。') : '');
  }, message => {setTypesError(message); setTypes([]);});

  const loadDetail = (name, entityId) => load('detail', async (signal, live) => {
    const body = await call(entityPath(name, entityId), signal);
    if (!live()) return;
    setDetailError('');
    setDetail(body);
  }, message => {setDetailError(message); setDetail(null);});

  useEffect(() => {loadWorkspaces();}, [region]);

  // A new workspace clears everything shown for the previous one before loading.
  const choose = name => {
    for (const section of ['entities', 'types', 'detail']) loaders.current[section].stop();
    setLoading(value => ({...value, entities: false, types: false, detail: false}));
    setWorkspace(name); setEntities([]); setTokens([undefined]); setPage(0); setTypes([]); setTypesNote('');
    setChosen([]); setDetail(null); setEntitiesError(''); setTypesError(''); setDetailError('');
    if (name) {loadEntities(name, 0, [undefined]); loadTypes(name);}
  };
  const pick = items => {
    loaders.current.detail.stop();
    setChosen(items); setDetail(null); setDetailError('');
    setLoading(value => ({...value, detail: false}));
    if (items[0]) loadDetail(workspace, items[0].entityId);
  };
  const turn = index => {
    loaders.current.detail.stop();
    setChosen([]); setDetail(null); setDetailError('');
    loadEntities(workspace, index, tokens);
  };
  const refresh = () => {loadWorkspaces(); if (workspace) choose(workspace);};

  const options = workspaces.map(name => ({value: name, label: name}));
  return <Container header={<Header variant="h2" description={t('Entities with their components and static property values. Time-series data and knowledge-graph queries are not served.', 'エンティティとそのコンポーネント、静的なプロパティ値です。時系列データとナレッジグラフのクエリは提供しません。')}
    actions={<Button iconName="refresh" loading={loading.workspaces} onClick={refresh}>{t('Refresh', '更新')}</Button>}>{t('Digital twin', 'デジタルツイン')}</Header>}>
    <SpaceBetween size="m">
      {workspacesError && <Alert type="error" header={t('Workspaces could not be listed', 'ワークスペースを一覧できません')}>{workspacesError}</Alert>}
      <FormField label={t('Workspace', 'ワークスペース')}>
        <Select selectedOption={workspace ? {value: workspace, label: workspace} : null} options={options} disabled={loading.workspaces}
          placeholder={options.length ? t('Choose a workspace', 'ワークスペースを選択') : t('No workspaces', 'ワークスペースはありません')}
          onChange={({detail: d}) => choose(d.selectedOption.value)}/>
      </FormField>
      {entitiesError && <Alert type="error" header={t('Entities could not be listed', 'エンティティを一覧できません')}>{entitiesError}</Alert>}
      {workspace && <SelectableTable label={t('Entities', 'エンティティ')} rowName={item => item.entityName + ' ' + item.entityId}
        items={entities} trackBy="entityId" selectedItems={chosen} loading={loading.entities}
        loadingText={t('Loading entities', 'エンティティを読み込み中')} onSelectionChange={({detail: d}) => pick(d.selectedItems)}
        header={<Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={loading.entities || page === 0} onClick={() => turn(page - 1)}>{t('Previous', '前へ')}</Button>
          <Button disabled={loading.entities || !tokens[page + 1]} onClick={() => turn(page + 1)}>{t('Next', '次へ')}</Button>
        </SpaceBetween>}>{t('Entities', 'エンティティ')}</Header>}
        empty={<Box textAlign="center">{t('No entities', 'エンティティはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: item => item.entityName, minWidth: 160},
          {id: 'id', header: t('Entity ID', 'エンティティ ID'), cell: item => item.entityId, minWidth: 200},
          {id: 'parent', header: t('Parent', '親'), cell: item => item.parentEntityId, minWidth: 140},
          {id: 'children', header: t('Children', '子'), cell: item => item.hasChildEntities ? t('Yes', 'あり') : t('No', 'なし'), minWidth: 100}]}/>}
      {detailError && <Alert type="error" header={t('The entity could not be read', 'エンティティを読み込めません')}>{detailError}</Alert>}
      {chosen[0] && detail && detail.entityId === chosen[0].entityId && componentRows(detail).map(component =>
        <Table key={component.name} items={propertyRows(detail.components[component.name])} trackBy="name"
          header={<Header variant="h3" description={component.componentTypeId + (component.description ? ' — ' + component.description : '')}>{component.name}</Header>}
          empty={<Box textAlign="center">{t('No properties', 'プロパティはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Property', 'プロパティ'), cell: item => <SpaceBetween direction="horizontal" size="xxs">{item.name}{item.required && <Badge>{t('required', '必須')}</Badge>}{item.inherited && <Badge color="grey">{t('inherited', '継承')}</Badge>}</SpaceBetween>, minWidth: 180},
            {id: 'type', header: t('Data type', 'データ型'), cell: item => item.type, minWidth: 140},
            {id: 'value', header: t('Value', '値'), cell: item => item.value ? item.value + (item.fromDefault ? ' ' + t('(default)', '（既定値）') : '') : '-', minWidth: 220}]}/>)}
      {chosen[0] && detail && detail.entityId === chosen[0].entityId && componentRows(detail).length === 0 &&
        <Box color="text-status-inactive">{t('This entity has no components.', 'このエンティティにはコンポーネントがありません。')}</Box>}
      {typesError && <Alert type="error" header={t('Component types could not be listed', 'コンポーネントタイプを一覧できません')}>{typesError}</Alert>}
      {typesNote && <Alert type="warning">{typesNote}</Alert>}
      {workspace && <Table items={types} trackBy="componentTypeId" loading={loading.types} loadingText={t('Loading component types', 'コンポーネントタイプを読み込み中')}
        header={<Header variant="h3" counter={'(' + types.length + ')'}>{t('Component types', 'コンポーネントタイプ')}</Header>}
        empty={<Box textAlign="center">{t('No component types', 'コンポーネントタイプはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Component type ID', 'コンポーネントタイプ ID'), cell: item => item.componentTypeId, minWidth: 220},
          {id: 'name', header: t('Name', '名前'), cell: item => item.componentTypeName || '-', minWidth: 140},
          {id: 'description', header: t('Description', '説明'), cell: item => item.description || '-', minWidth: 200}]}/>}
    </SpaceBetween>
  </Container>;
}
