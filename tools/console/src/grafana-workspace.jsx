import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {configurationText, createPermissionView, createSequencer, grafanaRoles, grafanaUserTypes, listUpgrades, readConfiguration, saveConfiguration, updatePermission, userProblem} from './grafana-workspace.mjs';

// Stored configuration and Grafana version of one workspace. Nothing runs:
// the options are kept and an upgrade is applied at once.
function Configuration({request, region, id, busy, write, t}) {
  const [stored, setStored] = useState(null);
  const [upgrades, setUpgrades] = useState([]);
  const [loadError, setLoadError] = useState('');
  const [plugins, setPlugins] = useState(false);
  const [alerting, setAlerting] = useState(false);
  const [version, setVersion] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [revision, setRevision] = useState(0);
  const reads = useMemo(() => createSequencer(), []);
  const pending = useRef(null);
  useEffect(() => () => {reads.cancel(); pending.current?.abort();}, [reads]);
  useEffect(() => {
    setLoadError('');
    reads.run(async signal => [await readConfiguration(request, region, id, signal), await listUpgrades(request, region, id, signal)]).then(result => {
      if (result.stale) return;
      if (result.error) {setStored(null); setUpgrades([]); setLoadError(result.error.message); return;}
      const [configuration, versions] = result.value;
      setStored(configuration); setUpgrades(versions); setPlugins(configuration.pluginAdminEnabled); setAlerting(configuration.unifiedAlertingEnabled); setVersion('');
    });
  }, [reads, request, region, id, revision]);
  async function save() {
    if (pending.current || !stored) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      await saveConfiguration(request, region, id, configurationText(plugins, alerting), version, controller.signal);
      if (!controller.signal.aborted) {setFeedback({type: 'success', message: t('Configuration saved', '設定を保存しました')}); setRevision(value => value + 1);}
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }
  return <Container header={<Header variant="h2" description={t('Stored only: no Grafana server runs, so these options have no effect and nothing is visualized.', '保存のみです。Grafana サーバーは動作しないため、これらのオプションに効果はなく、可視化も行われません。')}>
    {t('Workspace configuration', 'ワークスペース設定')}</Header>}>
    <form onSubmit={event => {event.preventDefault(); save();}}>
      <SpaceBetween size="m">
        {loadError && <Alert type="error" header={t('The configuration could not be read', '設定を読み込めませんでした')}>{loadError}</Alert>}
        {stored && <div>{t('Grafana version: ', 'Grafana バージョン: ')}{stored.grafanaVersion}</div>}
        {stored && <div>{t('Stored configuration: ', '保存されている設定: ')}<code>{stored.text}</code></div>}
        <Checkbox checked={plugins} disabled={busy || !stored} onChange={event => setPlugins(event.detail.checked)}>{t('Plugin management (plugins.pluginAdminEnabled)', 'プラグイン管理 (plugins.pluginAdminEnabled)')}</Checkbox>
        <Checkbox checked={alerting} disabled={busy || !stored} onChange={event => setAlerting(event.detail.checked)}>{t('Grafana alerting (unifiedAlerting.enabled)', 'Grafana アラート (unifiedAlerting.enabled)')}</Checkbox>
        <FormField label={t('Upgrade to version', 'アップグレード先のバージョン')} constraintText={t('Optional. A workspace cannot be downgraded.', '任意。ワークスペースはダウングレードできません。')}>
          <Select selectedOption={version ? {value: version, label: version} : null} disabled={busy || !stored || !upgrades.length}
            placeholder={upgrades.length ? t('Keep the current version', '現在のバージョンを維持') : t('No later version', '新しいバージョンはありません')}
            onChange={event => setVersion(event.detail.selectedOption.value)} options={upgrades.map(value => ({value, label: value}))}/>
        </FormField>
        <Button formAction="submit" variant="primary" disabled={busy || !stored}>{t('Save configuration', '設定を保存')}</Button>
        {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      </SpaceBetween>
    </form>
  </Container>;
}

// Roles of IAM Identity Center users and groups in one workspace.
function Permissions({request, region, id, busy, write, t}) {
  const [view, setView] = useState({page: 0, items: [], loading: true, error: '', hasNext: false});
  const [type, setType] = useState('SSO_USER');
  const [role, setRole] = useState('VIEWER');
  const [user, setUser] = useState('');
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  const controller = useRef(null);
  useEffect(() => {
    const created = createPermissionView(request, region, id, setView);
    controller.current = created; created.load();
    return () => {created.dispose(); pending.current?.abort();};
  }, [request, region, id]);
  async function change(action, entryRole, entryType, entryId) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const abort = new AbortController();
    pending.current = abort; setFeedback(null);
    try {
      await updatePermission(request, region, id, action, entryRole, entryType, entryId, abort.signal);
      if (!abort.signal.aborted) {
        if (action === 'ADD') setUser('');
        setFeedback({type: 'success', message: action === 'ADD' ? t('Role added', 'ロールを追加しました') : t('Role revoked', 'ロールを取り消しました')});
        controller.current?.refresh();
      }
    } catch (error) {
      if (!abort.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }
  const disabled = busy || view.loading;
  const problem = user.trim() ? userProblem(user) : 'empty';
  return <SpaceBetween size="s">
    {view.error && <Alert type="error" header={t('The permissions could not be listed', '権限を一覧できませんでした')}>{view.error}</Alert>}
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    <Table items={view.items} trackBy="key" loading={view.loading}
      empty={<Box>{t('No user or group has a role in this workspace.', 'このワークスペースでロールを持つユーザーやグループはありません。')}</Box>}
      header={<Header variant="h2" description={t('IDs are stored as given; they are not resolved against IAM Identity Center.', 'ID は入力のまま保存され、IAM Identity Center との照合は行われません。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={disabled || view.page === 0} onClick={() => controller.current?.previous()}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={disabled || !view.hasNext} onClick={() => controller.current?.next()}>{t('Next page', '次のページ')}</Button>
          <Button iconName="refresh" disabled={disabled} ariaLabel={t('Refresh permissions', '権限を再読み込み')} onClick={() => controller.current?.refresh()}/>
        </SpaceBetween>}>
        {t('Workspace permissions', 'ワークスペースの権限')} ({t('page ', 'ページ ')}{view.page + 1})</Header>}
      columnDefinitions={[
        {id: 'type', header: t('Type', '種別'), minWidth: 130, cell: row => row.type},
        {id: 'id', header: t('User or group ID', 'ユーザーまたはグループ ID'), minWidth: 320, cell: row => row.id},
        {id: 'role', header: t('Role', 'ロール'), minWidth: 110, cell: row => row.role},
        {id: 'actions', header: t('Actions', '操作'), minWidth: 130, cell: row => <Button disabled={disabled} onClick={() => change('REVOKE', row.role, row.type, row.id)}>{t('Revoke', '取り消し')}</Button>},
      ]}
      footer={<form onSubmit={event => {event.preventDefault(); if (!problem) change('ADD', role, type, user);}}>
        <SpaceBetween size="s">
          <FormField label={t('Type', '種別')} controlId="grafana-permission-type">
            <Select selectedOption={{value: type, label: type}} disabled={busy} options={grafanaUserTypes.map(value => ({value, label: value}))} onChange={event => setType(event.detail.selectedOption.value)}/>
          </FormField>
          <FormField label={t('User or group ID', 'ユーザーまたはグループ ID')} controlId="grafana-permission-user"
            errorText={problem === 'pattern' ? t('Enter an IAM Identity Center ID such as 1a2b3c4d5e-11112222-3333-4444-5555-666677778888.', '1a2b3c4d5e-11112222-3333-4444-5555-666677778888 のような IAM Identity Center の ID を入力してください。') : undefined}>
            <Input value={user} disabled={busy} onChange={event => setUser(event.detail.value)}/>
          </FormField>
          <FormField label={t('Role', 'ロール')} controlId="grafana-permission-role">
            <Select selectedOption={{value: role, label: role}} disabled={busy} options={grafanaRoles.map(value => ({value, label: value}))} onChange={event => setRole(event.detail.selectedOption.value)}/>
          </FormField>
          <Button formAction="submit" disabled={disabled || !!problem}>{t('Add role', 'ロールを追加')}</Button>
        </SpaceBetween>
      </form>}/>
  </SpaceBetween>;
}

export default function GrafanaWorkspace(props) {
  return <SpaceBetween size="l">
    <Configuration {...props}/>
    <Permissions {...props}/>
  </SpaceBetween>;
}
