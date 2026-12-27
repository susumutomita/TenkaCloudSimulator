import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import AttributeEditor from '@cloudscape-design/components/attribute-editor';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {claudeClient} from './claude-client.mjs';
import {isDefault, workspaceChanges} from './claude-workspace-form.mjs';

// The SDK accepts whitespace-only names. Keep the detail link accessible.
function displayName(item) {
  return item.name.trim() ? item.name : item.id;
}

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
  return result?.load === load ? result : {loading: true};
}

function Failure({error}) {
  const {t} = useLocale();
  if (error.status === 403) return <Alert type="error" header={t('Access denied','アクセスが拒否されました')}>
    {t('Your exercise identity does not have permission for this operation.', '現在の演習 ID にはこの操作の権限がありません。')}
  </Alert>;
  return <Alert type="error">{error.status === 404 ? t('Workspace not found. Refresh the list.', 'ワークスペースが見つかりません。一覧を更新してください。')
    : error.status === 400 ? t('Check the workspace settings and limits.', 'ワークスペースの設定と上限を確認してください。')
    : t('Could not complete the request.', '要求を完了できませんでした。')}{error.status ? ' (HTTP ' + error.status + ')' : ''}</Alert>;
}

function Models({api, id}) {
  const {t} = useLocale();
  const {data, error, loading} = useRead(useCallback(signal => api.models(id, signal), [api, id]));
  if (error) return <Failure error={error}/>;
  if (loading) return <StatusIndicator type="loading">{t('Loading models','モデルを読み込み中')}</StatusIndicator>;
  if (!data.length) return <StatusIndicator type="stopped">{t('No models configured','モデルが設定されていません')}</StatusIndicator>;
  return <SpaceBetween size="xs">
    <Box>{t('The operator mapped these IDs to local models. Availability depends on the local backend.',
      '運営者がローカルモデルに割り当てた ID です。利用できるかどうかはローカルの推論環境によります。')}</Box>
    {data.map(model => <Box key={model.id}>{model.display_name}</Box>)}
  </SpaceBetween>;
}

function Details({api, id, open}) {
  const {t} = useLocale();
  const {data, error, loading} = useRead(useCallback(signal => api.retrieve(id, signal), [api, id]));
  const heading = useRef(null);
  useEffect(() => { heading.current?.focus(); }, [id]);
  return <Container header={<Header variant="h2" actions={data && !data.archived_at && <SpaceBetween direction="horizontal" size="xs">
    <Button onClick={() => open('edit', data)}>{t('Edit','編集')}</Button>
    {!isDefault(data) && <Button onClick={() => open('archive', data)}>{t('Archive','アーカイブ')}</Button>}
  </SpaceBetween>}><span tabIndex={-1} ref={heading}>{t('Workspace details','ワークスペースの詳細')}</span></Header>}>
    {loading && <StatusIndicator type="loading">{t('Loading workspace','ワークスペースを読み込み中')}</StatusIndicator>}
    {error && <Failure error={error}/>}
    {data && <SpaceBetween size="m">
      <KeyValuePairs columns={2} items={[
        {label:t('Workspace name','ワークスペース名'), value:displayName(data)},
        {label:t('Workspace ID','ワークスペース ID'), value:data.id},
        {label:t('Display color','表示色'), value:data.display_color},
        {label:t('Tags','タグ'), value:Object.keys(data.tags).length
          ? Object.entries(data.tags).map(([key, value]) => <div key={key}>{key} = {value}</div>) : '—'},
      ]}/>
      {!data.archived_at && <section>
        <Header variant="h3">{t('Local inference','ローカル推論')}</Header>
        <Models api={api} id={id}/>
      </section>}
    </SpaceBetween>}
  </Container>;
}

function WorkspaceDialog({api, action, item, onSaving, close}) {
  const {t} = useLocale();
  const [name, setName] = useState(item?.name ?? '');
  const [tags, setTags] = useState(Object.entries(item?.tags ?? {}));
  const [error, setError] = useState(null);
  const [busy, setBusy] = useState(false);
  const pending = useRef(null);
  useEffect(() => () => {
    if (pending.current) {
      pending.current.abort();
      onSaving(false);
    }
  }, [onSaving]);

  const archive = action === 'archive';
  const title = archive ? t('Archive workspace','ワークスペースをアーカイブ')
    : item ? t('Edit workspace','ワークスペースを編集') : t('Create workspace','ワークスペースを作成');
  const {error:invalid, body, index:invalidRow, column:invalidColumn} = workspaceChanges(item, name, tags);
  const validation = {
    name:t('Enter a name of 1 to 255 characters.', '名前は1〜255文字で入力してください。'),
    key:t('Use 1–128 characters. Keys cannot start with anthropic.', 'anthropic で始まらない1〜128文字のキーを指定してください。'),
    value:t('Use up to 256 characters.', '値は256文字以内にしてください。'),
    duplicate:t('Tag keys must be unique, ignoring case.', '大文字と小文字の違いを除いて一意のキーを指定してください。'),
    size:t('Use up to 50 tags and 8 KiB in total.', 'タグは50個、合計8 KiBまでです。'),
  };
  const uncertain = error && !error.rejected;
  const cancel = () => { if (!pending.current) close({refresh: !!uncertain}); };
  async function submit() {
    if (pending.current || uncertain || (!archive && (invalid || !Object.keys(body).length))) return;
    const controller = new AbortController();
    pending.current = controller;
    setBusy(true); setError(null); onSaving(true);
    try {
      const {signal} = controller;
      const saved = archive ? await api.archive(item.id, signal) : item
        ? await api.update(item.id, body, signal) : await api.create(body, signal);
      if (!signal.aborted) close({refresh:true, saved});
    } catch (failure) {
      if (!controller.signal.aborted) setError(failure);
    } finally {
      if (!controller.signal.aborted) {
        pending.current = null;
        setBusy(false); onSaving(false);
      }
    }
  }

  return <Modal visible header={title} onDismiss={cancel} closeAriaLabel={t('Close','閉じる')}
    footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
      <Button variant="link" disabled={busy} onClick={cancel}>{uncertain ? t('Refresh list','一覧を更新') : t('Cancel','キャンセル')}</Button>
      <Button variant="primary" loading={busy} disabled={!!uncertain || (!archive && (!!invalid || !Object.keys(body).length))}
        onClick={submit}>{action === 'edit' ? t('Save changes','変更を保存') : title}</Button>
    </SpaceBetween></Box>}>
    <SpaceBetween size="m">
      {error && (uncertain ? <Alert type="warning">{t('The result is unknown. Refresh the list before trying again.',
        '結果を確認できませんでした。再試行する前に一覧を更新してください。')}</Alert> : <Failure error={error}/>)}
      {archive ? <>
        {item.name.trim() && <Box variant="strong">{item.name}</Box>}<Box>{item.id}</Box>
        <Alert type="warning">{t('Archiving permanently deletes all files in this workspace. You cannot undo this action.',
          'アーカイブすると、このワークスペース内の全ファイルが完全に削除されます。この操作は取り消せません。')}</Alert>
      </> : <>
        <FormField label={t('Workspace name','ワークスペース名')} constraintText={isDefault(item)
          ? t('The default workspace cannot be renamed.', 'デフォルトのワークスペース名は変更できません。') : validation.name}
          errorText={invalid === 'name' && name ? validation.name : undefined}>
          <Input value={name} disabled={busy || isDefault(item)} onChange={({detail}) => setName(detail.value)}/>
        </FormField>
        <FormField label={t('Tags','タグ')} errorText={invalid === 'size' ? validation.size : undefined}>
          <AttributeEditor items={tags} addButtonText={t('Add tag','タグを追加')} removeButtonText={t('Remove','削除')}
            removeButtonAriaLabel={row => t('Remove tag ','タグを削除 ') + row[0]} disableAddButton={busy || tags.length >= 50}
            onAddButtonClick={() => setTags([...tags, ['', '']])}
            onRemoveButtonClick={({detail}) => { if (!busy) setTags(tags.filter((_, i) => i !== detail.itemIndex)); }}
            definition={[t('Key','キー'),t('Value','値')].map((label, column) => ({
              label, errorText:(row, index) => index === invalidRow && column === invalidColumn ? validation[invalid] : undefined,
              control:(row, index) => <Input value={row[column]} disabled={busy}
                ariaLabel={label + ' ' + (index + 1)} onChange={({detail}) => setTags(tags.map((pair, i) =>
                  i === index ? pair.map((value, j) => j === column ? detail.value : value) : pair))}/>,
            }))}/>
        </FormField>
      </>}
    </SpaceBetween>
  </Modal>;
}

export default function ClaudeWorkspaces({request, region, onSaving}) {
  const {t, locale} = useLocale();
  const api = useMemo(() => claudeClient(request, region), [request, region]);
  const [archived, setArchived] = useState(false);
  const [includeDefault, setDefault] = useState(false);
  const [history, setHistory] = useState(['']);
  const after = history.at(-1);
  const [revision, setRevision] = useState(0);
  const [id, setId] = useState('');
  const [dialog, setDialog] = useState(null);
  const [notice, setNotice] = useState(null);
  const {data, loading, error} = useRead(useCallback(signal =>
    api.list({after, archived, includeDefault}, signal), [api, after, archived, includeDefault, revision]));

  function navigate(cursors = ['']) {
    setHistory(cursors);
    setId('');
    setNotice(null);
    setRevision(value => value + 1);
  }
  function open(action, item) {
    setDialog({action, item});
  }
  function close({refresh, saved}) {
    setDialog(null);
    if (refresh) navigate();
    if (saved) setNotice({action:dialog.action, name:displayName(saved)});
  }
  const success = {
    create:t('Created workspace', 'ワークスペースを作成しました'),
    edit:t('Updated workspace', 'ワークスペースを更新しました'),
    archive:t('Archived workspace', 'ワークスペースをアーカイブしました'),
  };
  return <ContentLayout header={<Header variant="h1"
    description={t('Manage regional workspaces and view local model mappings.', 'このリージョンのワークスペースを管理し、ローカルモデルの割り当てを確認できます。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" ariaLabel={t('Refresh list','一覧を更新')} loading={loading} onClick={() => navigate()}/>
      <Button variant="primary" onClick={() => open('create')}>{t('Create workspace','ワークスペースを作成')}</Button>
    </SpaceBetween>}>{t('Workspaces','ワークスペース')}</Header>}>
    <SpaceBetween size="l">
      {notice && <Alert type="success" dismissible dismissAriaLabel={t('Dismiss','閉じる')} onDismiss={() => setNotice(null)}>
        {success[notice.action]} — {notice.name}
      </Alert>}
      <Table items={data?.rows ?? []} loading={!!loading} loadingText={t('Loading workspaces','ワークスペースを読み込み中')}
        ariaLabels={{tableLabel:t('Workspaces','ワークスペース')}} wrapLines
        filter={<SpaceBetween direction="horizontal" size="m">
          <Checkbox checked={includeDefault} onChange={({detail}) => { setDefault(detail.checked); navigate(); }}>
            {t('Include default workspace','デフォルトのワークスペースを含める')}
          </Checkbox>
          <Checkbox checked={archived} onChange={({detail}) => { setArchived(detail.checked); navigate(); }}>
            {t('Include archived workspaces','アーカイブ済みのワークスペースを含める')}
          </Checkbox>
        </SpaceBetween>}
        pagination={<SpaceBetween direction="horizontal" size="xs" alignItems="center">
          <Button disabled={loading || history.length === 1} onClick={() => navigate(history.slice(0,-1))}>{t('Previous','前へ')}</Button>
          <Box>{t('Page ', 'ページ ')}{history.length}</Box>
          <Button disabled={!data?.next} onClick={() => navigate([...history, data.next])}>{t('Next','次へ')}</Button>
        </SpaceBetween>}
        columnDefinitions={[
          {id:'name', header:t('Workspace name','ワークスペース名'), cell:row =>
            <Button variant="inline-link" onClick={() => setId(row.id)}>{displayName(row)}</Button>},
          {id:'state', minWidth:126, header:t('Status','ステータス'), cell:row => row.archived_at
            ? <StatusIndicator type="stopped">{t('Archived','アーカイブ済み')}</StatusIndicator>
            : <StatusIndicator type="success">{isDefault(row) ? t('Default','デフォルト') : t('Active','アクティブ')}</StatusIndicator>},
          {id:'id', header:t('Workspace ID','ワークスペース ID'), cell:row => row.id},
          {id:'created', header:t('Created','作成日時'), cell:row => isDefault(row) ? '—' : new Date(row.created_at).toLocaleString(locale)},
        ]}
        empty={error ? <Failure error={error}/> : <Box textAlign="center" padding="m">
          {t('No workspaces match these filters.', 'この条件に一致するワークスペースはありません。')}
        </Box>}/>
      {id && <Details key={id} api={api} id={id} open={open}/>}
    </SpaceBetween>
    {dialog && <WorkspaceDialog api={api} {...dialog} close={close} onSaving={onSaving}/>}
  </ContentLayout>;
}
