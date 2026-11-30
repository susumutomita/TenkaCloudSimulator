import React,{useCallback,useLayoutEffect,useMemo,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Modal from '@cloudscape-design/components/modal';
import RadioGroup from '@cloudscape-design/components/radio-group';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {ecrTagMutabilityAvailable,ecrTagMutabilityClient,ecrTagMutabilityFailure,ecrTagMutabilityRepository} from './ecr-tag-mutability.mjs';

// Mount under the exact selected Private repository's settings, not a second
// ECR service. The parent supplies the normal console request and write lease.
export default function ECRTagMutability({request, settingsRequest, capabilities, authenticationRequired, region, principal,
  repository, scopeKey = null, origin = globalThis.location?.origin, acquireWrite, writeBlocked = false, onVerified}) {
  const {repositoryName,registryId,repositoryArn,createdAt} = repository || {};
  const api = useMemo(() => ecrTagMutabilityClient({
    request, settingsRequest, capabilities, authenticationRequired, region, principal, origin,
    repository:{repositoryName,registryId,repositoryArn,createdAt},
  }),[request,settingsRequest,capabilities,authenticationRequired,region,principal,origin,repositoryName,registryId,repositoryArn,createdAt,scopeKey]);
  if (!api) return null;
  return <Settings api={api} region={region} acquireWrite={acquireWrite} writeBlocked={writeBlocked} onVerified={onVerified}/>;
}
export {ecrTagMutabilityAvailable,ecrTagMutabilityRepository};

function Settings({api, region, acquireWrite, writeBlocked, onVerified}) {
  const {t} = useLocale();
  const active = useRef(null);
  const [state,setState] = useState(null), [draft,setDraft] = useState(null);
  // Never paint the previous repository or authority's confirmed values while
  // its asynchronous request is being retired.
  const view = state?.api === api ? state : null;
  const edit = draft?.api === api ? draft : null;
  const snapshot = view?.snapshot;
  const writing = view?.status === 'saving', opening = view?.status === 'opening';
  const canWrite = typeof acquireWrite === 'function';
  const cancel = useCallback(() => {
    const action = active.current;
    active.current = null;
    action?.controller.abort();
    action?.release?.();
  },[]);

  function complete(action) {
    if (active.current !== action || action.controller.signal.aborted) return false;
    active.current = null;
    action.release?.();
    return true;
  }
  const reload = useCallback(async () => {
    if (active.current?.release) return;
    cancel();
    const action = {controller:new AbortController()};
    active.current = action;
    setState({api,status:'loading'});
    setDraft(null);
    try {
      const snapshot = await api.read(action.controller.signal);
      if (complete(action)) setState({api,status:'ready',snapshot});
    } catch (error) {
      if (complete(action)) setState({api,status:'error',error:ecrTagMutabilityFailure(error)});
    }
  },[api,cancel]);
  useLayoutEffect(() => {
    void reload();
    return () => {cancel(); api.retire();};
  },[api,reload,cancel]);

  async function openEdit() {
    if (!canWrite || writeBlocked || active.current || view?.status !== 'ready' || !snapshot?.editable) return;
    const action = {controller:new AbortController()};
    active.current = action;
    setState({api,status:'opening',snapshot});
    try {
      const selected = await api.openEdit(snapshot,action.controller.signal);
      if (!complete(action)) return;
      setState({api,status:'ready',snapshot:selected});
      setDraft({api,snapshot:selected,mode:selected.mode});
    } catch (error) {
      if (!complete(action)) return;
      setState({api,status:'error',error:ecrTagMutabilityFailure(error)});
    }
  }
  function discard() {
    if (active.current?.release || !edit) return;
    api.discard(edit.snapshot);
    setDraft(null);
  }

  async function save(event) {
    event.preventDefault();
    if (!canWrite || writeBlocked || active.current || view?.status !== 'ready' || !edit ||
        edit.snapshot !== snapshot || !snapshot.editable || edit.mode === snapshot.mode) return;
    const release = acquireWrite();
    if (typeof release !== 'function') return;
    const action = {controller:new AbortController(),release};
    active.current = action;
    setState({api,status:'saving',snapshot});
    try {
      const verified = await api.save(snapshot,edit.mode,action.controller.signal);
      if (!complete(action)) return;
      setDraft(null);
      setState({api,status:'ready',snapshot:verified,verified:true});
      onVerified?.(verified);
    } catch (error) {
      if (!complete(action)) return;
      setDraft(null);
      setState({api,status:'error',error:ecrTagMutabilityFailure(error)});
    }
  }
  const header = t('Image tag immutability','イメージタグのイミュータビリティ');
  const editLabel = t('Edit image tag immutability','イメージタグのイミュータビリティを編集');
  const modes = {
    MUTABLE:t('Mutable','変更可能'),
    IMMUTABLE:t('Immutable','変更不可'),
    MUTABLE_WITH_EXCLUSION:t('Mutable with exclusions','変更可能（除外あり）'),
    IMMUTABLE_WITH_EXCLUSION:t('Immutable with exclusions','変更不可（除外あり）'),
  };
  const errors = {
    denied:t('This session could not access the repository settings. Check ECR permissions and sign-in.','リポジトリ設定にアクセスできません。ECR の権限とサインインを確認してください。'),
    missing:t('This repository is no longer in the selected Region. Return to the repository list.','選択したリージョンにリポジトリが見つかりません。一覧に戻ってください。'),
    changed:t('The repository or its settings changed. Refresh the settings or select the repository again.','リポジトリまたは設定が変更されました。設定を更新するか、リポジトリを選び直してください。'),
    'read-only':t('These tag settings are now read-only here. Refresh to view the current setting.','現在のタグ設定はこの画面では変更できません。最新の設定を確認するには更新してください。'),
    'stale-selection':t('The settings changed and this edit was discarded. Refresh tag settings, then reopen the editor.','設定が変更されたため、編集を破棄しました。タグ設定を更新してから編集を開き直してください。'),
    refused:t('ECR refused the setting change. Refresh before trying again.','ECR が設定の変更を受け付けませんでした。再操作前に設定を更新してください。'),
    unconfirmed:t('The save could not be verified. Refresh the settings before editing again.','保存を確認できませんでした。設定を更新してから編集してください。'),
  };
  return <Container header={<Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
    <Button iconName="refresh" disabled={!!edit||writing||opening} loading={!view||view.status==='loading'}
      onClick={reload}>{t('Refresh tag settings','タグ設定を更新')}</Button>
    {canWrite&&snapshot?.editable&&<Button onClick={openEdit}
      disabled={!!edit||writing||writeBlocked} loading={opening}>{editLabel}</Button>}
  </SpaceBetween>}>{header}</Header>}>
    <SpaceBetween size="m">
      <Box color="text-body-secondary">{t('Saved repository settings only. The simulator does not push or pull images.',
        'リポジトリに保存された設定のみです。このシミュレーターはイメージのプッシュやプルを行いません。')}</Box>
      {!view||view.status==='loading'?<StatusIndicator type="loading">{t('Reading tag settings…','タグ設定を読み込み中…')}</StatusIndicator>:null}
      {opening&&<StatusIndicator type="loading">{t('Opening tag settings…','タグ設定の編集を開いています…')}</StatusIndicator>}
      {view?.error&&<Alert type="error" header={t('Could not verify tag settings','タグ設定を確認できませんでした')}>
        {errors[view.error]||t('Refresh the repository settings and try again.','リポジトリ設定を更新して再試行してください。')}
      </Alert>}
      {view?.verified&&<Alert type="success">{t('Setting saved and verified.','設定を保存し、反映を確認しました。')}</Alert>}
      {snapshot&&<Box>{modes[snapshot.mode]}</Box>}
      {snapshot&&!snapshot.editable&&<Alert type="info">{t('Tag exclusion settings are read-only here.','タグの除外設定はこの画面では変更できません。')}</Alert>}
      {edit&&<Modal visible header={editLabel} closeAriaLabel={t('Close image tag settings','イメージタグ設定を閉じる')}
        onDismiss={discard}>
        <form onSubmit={save}><Form actions={<SpaceBetween direction="horizontal" size="xs">
          <Button formAction="none" disabled={writing} onClick={discard}>{t('Cancel','キャンセル')}</Button>
          <Button formAction="submit" variant="primary" disabled={writeBlocked||edit.mode===edit.snapshot.mode} loading={writing}>
            {t('Save changes','変更を保存')}
          </Button>
        </SpaceBetween>}>
          <SpaceBetween size="m">
            <Box><code className="resource-identifier">{edit.snapshot.repositoryName}</code> ({region})</Box>
            <FormField label={header} controlId="ecr-tag-mutability-mode">
              <RadioGroup value={edit.mode} items={['MUTABLE','IMMUTABLE'].map(value=>({value,label:modes[value],disabled:writing||writeBlocked}))}
                onChange={({detail})=>setDraft(current=>current?.api===api?{...current,mode:detail.value}:current)}/>
            </FormField>
          </SpaceBetween>
        </Form></form>
      </Modal>}
    </SpaceBetween>
  </Container>;
}
