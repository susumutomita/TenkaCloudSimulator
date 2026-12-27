import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Modal from '@cloudscape-design/components/modal';
import Pagination from '@cloudscape-design/components/pagination';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {codeCatalystClient, validDescription, validProjectName} from './codecatalyst.mjs';

const label = item => item.displayName || item.name;

function useRead(load) {
  const [result, setResult] = useState(null);
  useEffect(() => {
    const controller = new AbortController();
    const {signal} = controller;
    load(signal).then(data => {
      if (!signal.aborted) setResult({load, data});
    }, error => {
      if (!signal.aborted) setResult({load, error});
    });
    return () => controller.abort();
  }, [load]);
  return result?.load === load ? result : {loading:true};
}

function ReadState({error}) {
  const {t} = useLocale();
  if (!error) return <StatusIndicator type="loading">{t('Loading','読み込み中')}</StatusIndicator>;
  if (error.status === 403) return <Alert type="error" header={t('Access denied','アクセスが拒否されました')}>
    {t('Your current identity cannot perform this operation.', '現在の ID ではこの操作を実行できません。')}
  </Alert>;
  return <Alert type="error">{error.status === 409 ? t('A project with this name already exists.', '同じ名前のプロジェクトがあります。')
    : error.status === 404 ? t('Resource not found. Refresh the list.', 'リソースが見つかりません。一覧を更新してください。')
    : error.status === 402 ? t('This space has reached its project limit.', 'このスペースのプロジェクト数が上限に達しました。')
    : error.status === 400 ? t('Check the project name and description.', 'プロジェクト名と説明を確認してください。')
    : t('Could not complete the request.', 'リクエストを完了できませんでした。')}</Alert>;
}

function Collection({title, description, actions, result, columns, empty, onPageChange}) {
  const {t} = useLocale();
  const [page, setPage] = useState(1);
  const items = result.data ?? [];
  const pages = Math.ceil(items.length / 10);
  return <Table wrapLines items={items.slice((page - 1) * 10, page * 10)} columnDefinitions={columns}
    loading={!!result.loading} loadingText={t('Loading','読み込み中')} ariaLabels={{tableLabel:title}}
    header={<Header variant="h2" actions={actions} description={description}
      counter={result.data && '(' + items.length + ')'}>{title}</Header>}
    pagination={pages > 1 && <Pagination currentPageIndex={page} pagesCount={pages} ariaLabels={{paginationLabel:title}}
      onChange={({detail}) => { setPage(detail.currentPageIndex); onPageChange(); }}/>}
    empty={result.error ? <ReadState error={result.error}/> : <Box padding="m" textAlign="center">{empty}</Box>}/>;
}

function DetailHeading({children, actions}) {
  const ref = useRef(null);
  useEffect(() => { ref.current?.focus(); }, []);
  return <Header variant="h2" actions={actions}><span tabIndex={-1} ref={ref}>{children}</span></Header>;
}

function WorkflowDetails({api, project, id}) {
  const {t, locale} = useLocale();
  const {data, error} = useRead(useCallback(signal => api.workflow(project, id, signal), [api, project, id]));
  return <Container header={<DetailHeading>{t('Workflow details','ワークフローの詳細')}</DetailHeading>}>
    {data ? <KeyValuePairs columns={3} items={[
      {label:t('Name','名前'), value:data.name},
      {label:t('Status','ステータス'), value:data.status},
      {label:t('Run mode','実行モード'), value:data.runMode},
      {label:t('Source repository','ソースリポジトリ'), value:data.sourceRepositoryName},
      {label:t('Branch','ブランチ'), value:data.sourceBranchName},
      {label:t('Definition path','定義ファイルのパス'), value:data.definition.path},
      {label:t('Workflow ID','ワークフロー ID'), value:data.id},
      {label:t('Created','作成日時'), value:new Date(data.createdTime).toLocaleString(locale)},
      {label:t('Last updated','最終更新日時'), value:new Date(data.lastUpdatedTime).toLocaleString(locale)},
    ]}/> : <ReadState error={error}/>}
  </Container>;
}

function ProjectDetails({api, project, open}) {
  const {t} = useLocale();
  const [id, select] = useState('');
  const {data, error} = useRead(useCallback(signal => api.get(project, signal), [api, project]));
  const workflows = useRead(useCallback(signal => api.workflows(project, signal), [api, project]));
  return <SpaceBetween size="l">
    <Container header={<DetailHeading actions={data && <SpaceBetween direction="horizontal" size="xs">
      <Button onClick={() => open({action:'edit', item:data})}>{t('Edit','編集')}</Button>
      <Button onClick={() => open({action:'delete', item:data})}>{t('Delete','削除')}</Button>
    </SpaceBetween>}>{t('Project details','プロジェクトの詳細')}</DetailHeading>}>
      {data ? <KeyValuePairs columns={3} items={[
        {label:t('Project name','プロジェクト名'), value:label(data)},
        {label:t('Name in URL','URL 内のプロジェクト名'), value:data.name},
        {label:t('Description','説明'), value:data.description || '—'},
      ]}/> : <ReadState error={error}/>}
    </Container>
    {data && <Collection title={t('Workflows','ワークフロー')} result={workflows} onPageChange={() => select('')}
      description={t('Imported definitions are read-only. Workflow runs are unavailable.',
        '取り込んだ定義は参照専用です。ワークフローを実行することはできません。')}
      empty={t('No workflows in this project.', 'このプロジェクトにはワークフローがありません。')}
      columns={[
        {id:'name', header:t('Name','名前'), cell:row => <Button variant="inline-link" wrapText onClick={() => select(row.id)}>{row.name}</Button>},
        {id:'status', header:t('Status','ステータス'), cell:row =>
          <StatusIndicator type={row.status === 'ACTIVE' ? 'success' : 'error'}>{row.status}</StatusIndicator>},
        {id:'repository', header:t('Source repository','ソースリポジトリ'), cell:row => row.sourceRepositoryName},
        {id:'branch', header:t('Branch','ブランチ'), cell:row => row.sourceBranchName},
      ]}/>}
    {data && id && <WorkflowDetails key={id} api={api} project={project} id={id}/>}
  </SpaceBetween>;
}

function ProjectDialog({api, space, action, item, onSaving, close}) {
  const {t} = useLocale();
  const [name, setName] = useState('');
  const [description, setDescription] = useState(item?.description ?? '');
  const [error, setError] = useState(null);
  const [busy, setBusy] = useState(false);
  const pending = useRef(null);
  useEffect(() => () => {
    if (pending.current) {
      pending.current.abort();
      onSaving(false);
    }
  }, [onSaving]);

  const create = action === 'create', remove = action === 'delete';
  const title = create ? t('Create project','プロジェクトを作成')
    : remove ? t('Delete project','プロジェクトを削除') : t('Edit project','プロジェクトを編集');
  const uncertain = error && !(error.status >= 400 && error.status < 500);
  const disabled = !!uncertain || (create && !validProjectName(name)) || (!remove && !validDescription(description))
    || (action === 'edit' && description === (item.description ?? ''));
  const cancel = () => { if (!pending.current) close(!!uncertain); };
  async function submit() {
    if (pending.current || disabled) return;
    const controller = new AbortController();
    const {signal} = controller;
    pending.current = controller;
    setBusy(true); setError(null); onSaving(true);
    try {
      const saved = create ? await api.create(name, description, signal) : remove
        ? await api.remove(item.name, signal) : await api.update(item.name, description, signal);
      if (!signal.aborted) close(true, {action, name:label(saved)});
    } catch (failure) {
      if (!signal.aborted) setError(failure);
    } finally {
      if (!signal.aborted) {
        pending.current = null;
        setBusy(false); onSaving(false);
      }
    }
  }

  return <Modal visible header={title} closeAriaLabel={t('Close','閉じる')} onDismiss={cancel}
    footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
      <Button variant="link" disabled={busy} onClick={cancel}>{uncertain ? t('Refresh','更新') : t('Cancel','キャンセル')}</Button>
      <Button variant="primary" loading={busy} disabled={disabled} onClick={submit}>
        {create ? title : remove ? t('Delete','削除') : t('Save changes','変更を保存')}
      </Button>
    </SpaceBetween></Box>}>
    <SpaceBetween size="m">
      {error && (uncertain ? <Alert type="warning">{t('The result is unknown. Refresh before trying again.',
        '結果を確認できませんでした。再試行する前に一覧を更新してください。')}</Alert> : <ReadState error={error}/>)}
      <KeyValuePairs columns={2} items={[
        {label:t('Space','スペース'), value:space},
        ...(item ? [{label:t('Project name','プロジェクト名'), value:label(item)}] : []),
      ]}/>
      {create && <FormField label={t('Project name','プロジェクト名')}
        constraintText={t('Use 3–63 letters or digits. Separate words with a space, hyphen, period or underscore.',
          '3〜63文字の半角英数字を入力してください。区切りにはスペース、ハイフン、ピリオド、アンダースコアを使えます。')}
        errorText={name && !validProjectName(name) ? t('Enter a valid project name.', '有効なプロジェクト名を入力してください。') : undefined}>
        <Input value={name} disabled={busy} onChange={({detail}) => setName(detail.value)}/>
      </FormField>}
      {remove ? <Alert type="warning">{t('Deleting this project permanently removes its imported workflow metadata. You cannot undo this action.',
        'プロジェクトを削除すると、取り込んだワークフロー情報も完全に削除されます。この操作は取り消せません。')}</Alert>
        : <FormField label={t('Description','説明')}
          constraintText={t('Optional. Start with a letter or digit and use up to 200 characters.',
            '任意。先頭は半角英数字で、200文字以内にしてください。')}
          errorText={!validDescription(description) ? t('Use English letters, digits, spaces or the characters - _ . , ; : / + = ? & $ %.',
            '半角英数字、スペース、記号 - _ . , ; : / + = ? & $ % が使えます。') : undefined}>
          <Input value={description} disabled={busy} onChange={({detail}) => setDescription(detail.value)}/>
        </FormField>}
    </SpaceBetween>
  </Modal>;
}

function Projects({api, space, onSaving}) {
  const {t} = useLocale();
  const [project, select] = useState('');
  const [revision, reload] = useState(0);
  const [dialog, open] = useState(null);
  const [notice, notify] = useState(null);
  const projects = useMemo(() => api.projects(space), [api, space]);
  const result = useRead(useCallback(signal => projects.list(signal), [projects, revision]));
  const success = {
    create:t('Created project','プロジェクトを作成しました'),
    edit:t('Updated project','プロジェクトを更新しました'),
    delete:t('Deleted project','プロジェクトを削除しました'),
  };
  function close(refresh, saved) {
    open(null);
    if (refresh) {
      notify(saved);
      select('');
      reload(value => value + 1);
    }
  }
  return <SpaceBetween size="l">
    {notice && <Alert type="success" dismissible dismissAriaLabel={t('Dismiss','閉じる')} onDismiss={() => notify(null)}>
      {success[notice.action]} — {notice.name}
    </Alert>}
    <Collection key={revision} title={t('Projects in this space','スペース内のプロジェクト')} result={result}
      actions={<Button variant="primary" disabled={!result.data} onClick={() => open({action:'create'})}>
        {t('Create project','プロジェクトを作成')}
      </Button>}
      empty={t('No projects in this space.', 'このスペースにはプロジェクトがありません。')}
      onPageChange={() => select('')}
      columns={[
        {id:'name', header:t('Project name','プロジェクト名'), cell:row =>
          <Button variant="inline-link" wrapText onClick={() => select(row.name)}>{label(row)}</Button>},
        {id:'description', header:t('Description','説明'), cell:row => row.description || '—'},
      ]}/>
    {project && <ProjectDetails key={project} api={projects} project={project} open={open}/>}
    {dialog && <ProjectDialog api={projects} space={space} {...dialog} onSaving={onSaving} close={close}/>}
  </SpaceBetween>;
}

function SpacePicker({api, spaces, selected, onSelect, onSaving}) {
  const {t} = useLocale();
  const options = spaces.map(row => ({label:label(row), value:row.name, description:row.name}));
  const choice = options.find(option => option.value === selected) ?? options[0];
  const {data, error} = useRead(useCallback(signal => api.getSpace(choice.value, signal), [api, choice.value]));
  return <SpaceBetween size="l">
    <Container>
      <ColumnLayout columns={2}>
        <FormField label={t('Space','スペース')}>
          <Select options={options} selectedOption={choice} onChange={({detail}) => onSelect(detail.selectedOption.value)}/>
        </FormField>
        {data ? <KeyValuePairs columns={2} items={[
          {label:t('Space Region','スペースのリージョン'), value:data.regionName},
          {label:t('Description','説明'), value:data.description || '—'},
        ]}/> : <ReadState error={error}/>}
      </ColumnLayout>
    </Container>
    {data && <Projects key={data.name} api={api} space={data.name} onSaving={onSaving}/>}
  </SpaceBetween>;
}

export function CodeCatalystProjects({request, onSaving}) {
  const {t} = useLocale();
  const api = useMemo(() => codeCatalystClient(request), [request]);
  const [selected, select] = useState('');
  const [revision, reload] = useState(0);
  const {data, error, loading} = useRead(useCallback(signal => api.spaces(signal), [api, revision]));
  return <ContentLayout header={<Header variant="h1"
    description={t('Manage projects in an existing CodeCatalyst space and inspect workflow metadata.',
      '既存の CodeCatalyst スペースでプロジェクトを管理し、ワークフロー情報を確認できます。')}
    actions={<SpaceBetween direction="horizontal" size="s" alignItems="center">
      {data && <Link href="/_simulator/docs/codecatalyst.html">{t('CodeCatalyst API reference','CodeCatalyst API リファレンス')}</Link>}
      <Button iconName="refresh" ariaLabel={t('Refresh','更新')} loading={!!loading} onClick={() => reload(value => value + 1)}/>
    </SpaceBetween>}>
    {t('Projects','プロジェクト')}
  </Header>}>
    {!data ? <ReadState error={error}/> : !data.length ? <Alert header={t('No spaces','スペースがありません')}>
      {t('The operator can import spaces once per database at startup with ',
        '運営者は起動時にデータベースごとに一度だけスペースを取り込めます。起動オプションは ')}
      <code>--codecatalyst-fixture</code>
      {t('. If all spaces were deleted, use a new database for another import.',
        ' です。すべてのスペースを削除した後に取り込むには、新しいデータベースが必要です。')}
    </Alert> : <SpacePicker api={api} spaces={data} selected={selected} onSelect={select} onSaving={onSaving}/>}
  </ContentLayout>;
}
