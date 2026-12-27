import React, {useCallback, useLayoutEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {clusterLimit, draftIssue, rosaClient} from './rosa.mjs';

function ClusterForm({cluster, regions, deleting, cancel, submit}) {
  const {t} = useLocale();
  const [draft, setDraft] = useState(() => ({
    name: '', role: 'demo-installer', region: regions[0], multi: cluster?.multi ?? false,
    workers: String(cluster?.workers ?? 2), confirmation: ''
  }));
  const [issue, setIssue] = useState('');
  const change = values => { setDraft({...draft, ...values}); setIssue(''); };
  const field = key => ({value: draft[key], onChange: ({detail}) => change({[key]: detail.value})});
  const counts = draft.multi ? t('Enter 3, 6, 9 or 12.', '3、6、9、12 のいずれかを入力してください。')
    : t('Enter a whole number from 2 to 12.', '2〜12 の整数を入力してください。');
  const nameRule = t('Use 1–15 lowercase letters, digits or hyphens. Start with a letter and end with a letter or digit.',
    '半角英小文字、数字、ハイフンの1〜15文字で、先頭は英字、末尾は英字または数字にしてください。');
  const roleRule = t('Use 1–64 letters, digits, underscores or hyphens. No role is assumed.',
    '半角英数字、アンダースコア、ハイフンの1〜64文字で入力してください。ロールの引き受けは行いません。');
  const confirmed = !deleting || draft.confirmation === cluster.name;
  function save(event) {
    event.preventDefault();
    if (!confirmed) return;
    if (deleting) return submit(client => client.remove(cluster, draft.confirmation));
    const issue = draftIssue(draft, cluster);
    if (issue) return setIssue(issue);
    submit(client => client.save(draft, cluster));
  }
  return <form onSubmit={save}>
    <Form actions={<SpaceBetween direction="horizontal" size="s">
      <Button formAction="none" variant="link" onClick={cancel}>{t('Cancel', 'キャンセル')}</Button>
      <Button formAction="submit" variant="primary" disabled={!confirmed}>{deleting ? t('Delete', '削除') :
        cluster ? t('Save changes', '変更を保存') : t('Create', '作成')}</Button>
    </SpaceBetween>}>
      <Container header={<Header variant="h2">{cluster?.name ?? t('Cluster settings', 'クラスター設定')}</Header>}>
        <SpaceBetween size="m">
          {deleting ? <FormField label={t('Confirm cluster name', 'クラスター名の確認')}
            description={t('To permanently delete the saved settings, enter ', '保存した設定を完全に削除するには、この名前を入力してください。') + cluster.name}>
            <Input autoFocus {...field('confirmation')}/>
          </FormField> : <>
            {!cluster && <>
              <FormField label={t('Cluster name', 'クラスター名')} constraintText={issue === 'name' ? null : nameRule} errorText={issue === 'name' ? nameRule : null}>
                <Input autoFocus {...field('name')}/>
              </FormField>
              <FormField label={t('Region', 'リージョン')}>
                <Select selectedOption={{label: draft.region, value: draft.region}} options={regions.map(value => ({label: value, value}))}
                  onChange={({detail}) => change({region: detail.selectedOption.value})}/>
              </FormField>
              <FormField label={t('Installer role name', 'インストーラーロール名')} constraintText={issue === 'role' ? null : roleRule} errorText={issue === 'role' ? roleRule : null}>
                <Input {...field('role')}/>
              </FormField>
              <Checkbox checked={draft.multi} onChange={({detail}) => change({multi: detail.checked})}>
                {t('Use multiple Availability Zones', '複数のアベイラビリティーゾーンを使用')}
              </Checkbox>
            </>}
            <FormField label={t('Desired workers', '希望ワーカー数')} constraintText={issue === 'workers' ? null : counts}
              errorText={issue === 'workers' ? counts : issue === 'unchanged' ? t('Enter a different count.', '別の台数を指定してください。') : null}>
              <Input type="number" inputMode="numeric" autoFocus={!!cluster} {...field('workers')}/>
            </FormField>
          </>}
        </SpaceBetween>
      </Container>
    </Form>
  </form>;
}

function ClusterList({rows, open, create}) {
  const {t} = useLocale();
  const title = t('Saved configurations', '保存済みの設定');
  return <Table wrapLines trackBy="id" ariaLabels={{tableLabel: title}} items={rows}
    header={<Header variant="h2" counter={'(' + rows.length + '/' + clusterLimit + ')'}
      actions={<Button variant="primary" disabled={rows.length >= clusterLimit} onClick={create}>{t('Create cluster', 'クラスターを作成')}</Button>}>
      {title}</Header>}
    columnDefinitions={[
      {id: 'name', header: t('Name', '名前'), cell: row => <Button variant="inline-link" onClick={() => open(row.id)}>{row.name}</Button>},
      {id: 'region', header: t('Region', 'リージョン'), cell: row => row.region},
      {id: 'workers', header: t('Desired workers', '希望ワーカー数'), cell: row => row.workers},
      {id: 'state', header: t('State', '状態'), cell: row => <StatusIndicator type="pending">{row.state}</StatusIndicator>}
    ]}
    empty={<Box textAlign="center" padding="m">{t('No cluster settings saved.', '保存済みのクラスター設定がありません。')}</Box>}/>;
}

function Detail({cluster, edit, remove}) {
  const {t, locale} = useLocale();
  return <Container header={<Header variant="h2" actions={<SpaceBetween direction="horizontal" size="s">
    <Button onClick={remove}>{t('Delete cluster', 'クラスターを削除')}</Button>
    <Button variant="primary" onClick={edit}>{t('Edit workers', 'ワーカー数を編集')}</Button>
  </SpaceBetween>}>{t('Cluster settings', 'クラスター設定')}</Header>}>
    <KeyValuePairs columns={2} items={[
      {label: t('Cluster ID', 'クラスター ID'), value: <code className="resource-identifier">{cluster.id}</code>},
      {label: t('State', '状態'), value: <StatusIndicator type="pending">{cluster.state}</StatusIndicator>},
      {label: t('Region', 'リージョン'), value: cluster.region},
      {label: t('Desired workers', '希望ワーカー数'), value: cluster.workers},
      {label: t('Availability Zones', 'アベイラビリティーゾーン'), value: cluster.multi ? t('Multiple', '複数') : t('Single', '単一')},
      {label: t('Created', '作成日時'), value: new Date(cluster.created).toLocaleString(locale)},
      {label: t('Installer role ARN', 'インストーラーロール ARN'), value: <code className="resource-identifier">{cluster.role}</code>}
    ]}/>
  </Container>;
}

export default function ROSAView({request, scope, controls}) {
  const {t} = useLocale();
  const [view, setView] = useState({busy: true});
  const {id, rows, cluster, panel, busy, writing, saved, failure} = view;
  const heading = useRef(null);
  const active = useRef(null);

  // A principal or navigation change remounts this pane. Superseded reads
  // must also be ignored when the transport cannot cancel them.
  const show = useCallback(async (id, change, focus = true) => {
    if (active.current?.writing) return;
    active.current?.controller.abort();
    const task = {controller: new AbortController(), writing: !!change};
    active.current = task;
    const api = rosaClient(request, task.controller.signal);
    setView({id, busy: true, writing: task.writing});
    if (focus) heading.current?.focus();
    try {
      if (change) {
        id = await change(api);
        if (active.current !== task) return;
        task.writing = false;
        setView({id, busy: true, saved: true});
      }
      const result = id ? {cluster: await api.detail(id)} : {rows: await api.list()};
      if (active.current === task) setView({id, saved: !!change, ...result});
    } catch (cause) {
      if (active.current === task) setView({id, saved: !!change && !task.writing,
        failure: {status: cause?.status, writing: task.writing}});
    } finally {
      if (active.current === task) active.current = null;
    }
  }, [request]);
  useLayoutEffect(() => {
    show('', null, false);
    return () => {
      active.current?.controller.abort();
      active.current = null;
    };
  }, [show]);

  function errorText() {
    switch (failure.status) {
      case 400: return t('Check the name, role and worker count before trying again.', '名前、ロール、ワーカー数を確認してください。');
      case 403: return t('Only the configured owner can manage clusters.', '設定された所有者だけがクラスターを管理できます。');
      case 404: return t('Cluster not found. Return to the list.', 'クラスターが見つかりません。一覧に戻ってください。');
      case 409: return t('Refresh and check for an existing name or a full quota.', '更新して、名前の重複や作成数の上限を確認してください。');
      default: return failure.writing
        ? t('The change could not be confirmed. Refresh before trying again.', '変更結果を確認できません。再試行の前に更新してください。')
        : t('Could not read cluster settings. Try Refresh.', 'クラスター設定を読み取れません。「更新」で再試行してください。');
    }
  }
  const title = panel === 'delete' ? t('Delete cluster', 'クラスターを削除')
    : panel === 'create' ? t('Create cluster', 'クラスターを作成')
    : panel === 'edit' ? t('Edit workers', 'ワーカー数を編集')
    : cluster?.name ?? (id ? t('Cluster', 'クラスター') : t('ROSA clusters', 'ROSA クラスター'));
  const actions = !panel && <SpaceBetween direction="horizontal" size="s">
    {id && <Button disabled={writing} onClick={() => show('')}>{t('Back to clusters', 'クラスター一覧に戻る')}</Button>}
    <Button disabled={busy} onClick={() => show(id)}>{t('Refresh', '更新')}</Button>
  </SpaceBetween>;
  return <>
    {controls}
    <main style={{maxWidth: 1120, padding: 'clamp(12px, 3vw, 36px)', margin: 'auto'}}>
      <ContentLayout header={<Header variant="h1" actions={actions}>
        <span ref={heading} tabIndex={-1}>{title}</span>
      </Header>}>
        <SpaceBetween size="l">
          <Alert type="info" header="Red Hat OpenShift Service on AWS">
            {t('Settings stay in this simulator. The cluster stays pending because the simulator does not provision AWS resources or run OpenShift.',
              '設定はローカルに保存されます。AWS リソースの作成や OpenShift の起動は行わないため、状態は pending のままです。')}
          </Alert>
          {saved && <div role="status"><Alert type="success">{t('Changes saved.', '変更を保存しました。')}</Alert></div>}
          {failure && <div role="alert"><Alert type="error">{errorText()}</Alert></div>}
          {busy && <Box role="status">{writing ? t('Saving…', '保存中…') : t('Loading…', '読み込み中…')}</Box>}
          {panel && <ClusterForm cluster={cluster} regions={scope.regions} deleting={panel === 'delete'}
            cancel={() => { setView({id, rows, cluster}); heading.current?.focus(); }} submit={change => show(id, change)}/>}
          {!panel && rows && <ClusterList rows={rows} open={show} create={() => setView({rows, panel: 'create'})}/>}
          {!panel && cluster && <Detail cluster={cluster} edit={() => setView({id, cluster, panel: 'edit'})}
            remove={() => setView({id, cluster, panel: 'delete'})}/>}
        </SpaceBetween>
      </ContentLayout>
    </main>
  </>;
}
