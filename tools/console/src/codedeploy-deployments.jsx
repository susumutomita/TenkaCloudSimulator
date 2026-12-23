import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Pagination from '@cloudscape-design/components/pagination';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {bundleTypes, codeDeployCall, codeDeployPages, createLatest, deploymentInput, deploymentPage, groupInput, loadSection, pagerAdvance, runWrite,
  stopInput, validGroupName, validRevision, validRole} from './codedeploy-deployments.mjs';

const empty = key => ({key, loading: false, items: [], nextToken: '', error: ''});
const idle = key => ({key, busy: false, error: '', done: ''});
const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Deployment groups of one application and deployments of one group. Each
// section loads on its own, keeps its own error and drops the answer of a
// load that was started for an earlier selection.
export default function CodeDeployDeployments({region, request}) {
  const {t} = useLocale();
  const [applications, setApplications] = useState(empty(''));
  const [application, setApplication] = useState('');
  const [groups, setGroups] = useState(empty(''));
  const [group, setGroup] = useState('');
  const [deployments, setDeployments] = useState(empty(''));
  const [pager, setPager] = useState({tokens: [''], index: 0});
  const [groupWrite, setGroupWrite] = useState(idle(''));
  const [deployWrite, setDeployWrite] = useState(idle(''));
  const [name, setName] = useState(''), [role, setRole] = useState('');
  const [bucket, setBucket] = useState(''), [key, setKey] = useState(''), [bundle, setBundle] = useState(bundleTypes[0]);
  const loads = useRef(null);
  if (!loads.current) loads.current = {applications: createLatest(), groups: createLatest(), deployments: createLatest()};
  const selection = useRef({application: '', target: ''});
  selection.current = {application, target: application && group ? application + '/' + group : ''};

  const loadApplications = () => loadSection(loads.current.applications, region, async signal =>
    ({items: await codeDeployPages(request, region, 'ListApplications', {}, 'applications', signal)}), setApplications);
  const loadGroups = app => app ? loadSection(loads.current.groups, app, async signal =>
    ({items: await codeDeployPages(request, region, 'ListDeploymentGroups', {applicationName: app}, 'deploymentGroups', signal)}), setGroups)
    : (loads.current.groups.cancel(), setGroups(empty('')));
  const loadDeployments = (app, name, token, tokens, index) => {
    if (!app || !name) {loads.current.deployments.cancel(); setDeployments(empty('')); return undefined;}
    return loadSection(loads.current.deployments, app + '/' + name, signal => deploymentPage(request, region, app, name, token, signal), state => {
      setDeployments(state);
      if (!state.loading && !state.error) setPager({tokens: pagerAdvance(tokens, index, state.nextToken), index});
    });
  };
  useEffect(() => {
    loadApplications();
    const held = loads.current;
    return () => {held.applications.cancel(); held.groups.cancel(); held.deployments.cancel();};
  }, [region, request]);

  const chooseApplication = value => {
    setApplication(value); setGroup(''); setGroupWrite(idle(value)); setDeployWrite(idle(''));
    setPager({tokens: [''], index: 0});
    loadGroups(value); loadDeployments('', '');
  };
  const chooseGroup = value => {
    setGroup(value); setDeployWrite(idle(application + '/' + value)); setPager({tokens: [''], index: 0});
    loadDeployments(application, value, '', [''], 0);
  };
  const turn = index => loadDeployments(application, group, pager.tokens[index], pager.tokens, index);
  const target = selection.current.target;
  const writeGroup = (work, done) => runWrite(() => selection.current.application, application, async () => {await work(); return done;}, setGroupWrite)
    .then(current => {if (current) loadGroups(application); return current;});
  const writeDeployment = (work, done) => runWrite(() => selection.current.target, target, async () => {await work(); return done;}, setDeployWrite)
    .then(current => {if (current) loadDeployments(application, group, '', [''], 0);});
  const groupBusy = groupWrite.busy && groupWrite.key === application;
  const deployBusy = deployWrite.busy && deployWrite.key === target;
  const columns = [
    {id: 'id', header: t('Deployment ID', 'デプロイ ID'), minWidth: 150, cell: item => exact(item.id)},
    {id: 'status', header: t('Status', 'ステータス'), minWidth: 140, cell: item =>
      <StatusIndicator type={item.status === 'Failed' ? 'error' : item.status === 'Stopped' ? 'stopped' : 'in-progress'}>{item.status}</StatusIndicator>},
    {id: 'created', header: t('Created (UTC)', '作成 (UTC)'), minWidth: 220, cell: item => item.created},
    {id: 'completed', header: t('Completed (UTC)', '完了 (UTC)'), minWidth: 220, cell: item => item.completed || '-'},
    {id: 'error', header: t('Error code', 'エラーコード'), minWidth: 150, cell: item => item.error || '-'},
    {id: 'rollback', header: t('Rollback', 'ロールバック'), minWidth: 260, cell: item => item.rollback || '-'},
    {id: 'actions', header: t('Actions', '操作'), minWidth: 260, cell: item => item.stoppable ? <SpaceBetween direction="horizontal" size="xs">
      <Button disabled={deployBusy} onClick={() => writeDeployment(() => codeDeployCall(request, region, 'StopDeployment', stopInput(item.id, false)), t('Deployment stopped', 'デプロイを停止しました'))}>{t('Stop', '停止')}</Button>
      <Button disabled={deployBusy} onClick={() => writeDeployment(() => codeDeployCall(request, region, 'StopDeployment', stopInput(item.id, true)), t('Deployment stopped; rollback requested', 'デプロイを停止し、ロールバックを要求しました'))}>{t('Stop and roll back', '停止してロールバック')}</Button>
    </SpaceBetween> : '-'},
  ];
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={application ? '(' + groups.items.length + ')' : undefined}
      description={t('Deployment groups of the Server compute platform. Tag filters are stored and never matched: the simulator has no instance to deploy to.', 'Server コンピューティングプラットフォームのデプロイグループです。タグフィルターは保存されますが照合されません。シミュレーターにはデプロイ先のインスタンスがありません。')}
      actions={<Button iconName="refresh" ariaLabel={t('Refresh applications and deployment groups', 'アプリケーションとデプロイグループを更新')} disabled={applications.loading}
        onClick={() => {loadApplications(); loadGroups(application);}}/>}>{t('Deployment groups', 'デプロイグループ')}</Header>}>
      <SpaceBetween size="m">
        {applications.error && <Alert type="error" header={t('Applications could not be listed', 'アプリケーションを一覧表示できません')}>{applications.error}</Alert>}
        <FormField label={t('Application', 'アプリケーション')}>
          <Select selectedOption={application ? {value: application, label: application} : null} statusType={applications.loading ? 'loading' : 'finished'}
            placeholder={t('Choose an application', 'アプリケーションを選択')} empty={t('No applications', 'アプリケーションはありません')}
            options={applications.items.map(value => ({value, label: value}))} onChange={e => chooseApplication(e.detail.selectedOption.value)}/></FormField>
        {groups.error && <Alert type="error" header={t('Deployment groups could not be listed', 'デプロイグループを一覧表示できません')}>{groups.error}</Alert>}
        {application && <SelectableTable label={t('Deployment groups', 'デプロイグループ')} rowName={item => item.name}
          items={groups.items.map(value => ({name: value}))} loading={groups.loading} trackBy="name" variant="embedded"
          selectedItems={group ? [{name: group}] : []} onSelectionChange={e => chooseGroup(e.detail.selectedItems[0].name)}
          empty={t('No deployment groups', 'デプロイグループはありません')}
          columnDefinitions={[{id: 'name', header: t('Deployment group', 'デプロイグループ'), minWidth: 200, cell: item => item.name}]}/>}
        {groupWrite.error && groupWrite.key === application && <Alert type="error">{groupWrite.error}</Alert>}
        {groupWrite.done && groupWrite.key === application && <Alert type="success">{groupWrite.done}</Alert>}
        {application && <form onSubmit={e => {e.preventDefault(); const input = groupInput(application, name, role);
          writeGroup(() => codeDeployCall(request, region, 'CreateDeploymentGroup', input), t('Deployment group created', 'デプロイグループを作成しました')).then(created => {if (created) setName('');});}}>
          <SpaceBetween size="s">
            <FormField label={t('New deployment group name', '新しいデプロイグループ名')} errorText={name && !validGroupName(name) ? t('Use 1 to 100 characters without a forward slash, asterisk or question mark.', 'スラッシュ、アスタリスク、疑問符を含まない 1〜100 文字にしてください。') : undefined}>
              <Input value={name} disabled={groupBusy} onChange={e => setName(e.detail.value)}/></FormField>
            <FormField label={t('Service role ARN', 'サービスロール ARN')} description={t('Stored only; the role is not assumed.', '保存されるだけで、ロールは引き受けられません。')}
              errorText={role && !validRole(role) ? t('Enter an IAM role ARN.', 'IAM ロールの ARN を入力してください。') : undefined}>
              <Input value={role} disabled={groupBusy} onChange={e => setRole(e.detail.value)}/></FormField>
            <SpaceBetween direction="horizontal" size="xs">
              <Button formAction="submit" variant="primary" disabled={groupBusy || !validGroupName(name) || !validRole(role)}>{t('Create deployment group', 'デプロイグループを作成')}</Button>
              <Button formAction="none" disabled={groupBusy || !group} onClick={() => {const removed = group; chooseGroup('');
                writeGroup(() => codeDeployCall(request, region, 'DeleteDeploymentGroup', {applicationName: application, deploymentGroupName: removed}), t('Deployment group deleted', 'デプロイグループを削除しました'));}}>
                {t('Delete selected group', '選択したグループを削除')}</Button>
            </SpaceBetween>
          </SpaceBetween>
        </form>}
      </SpaceBetween>
    </Container>
    {target && <Container header={<Header variant="h2" counter={'(' + deployments.items.length + (deployments.nextToken ? '+' : '') + ')'}
      description={t('A deployment is Created, then InProgress, and fails with NO_INSTANCES 10 seconds after its creation unless it is stopped. Refresh to read the current status.', 'デプロイは Created、InProgress の順に進み、停止しない限り作成の 10 秒後に NO_INSTANCES で失敗します。現在のステータスは更新して確認してください。')}
      actions={<Button iconName="refresh" ariaLabel={t('Refresh deployments', 'デプロイを更新')} disabled={deployments.loading} onClick={() => turn(pager.index)}/>}>
      {t('Deployments of ', 'デプロイ: ')}{target}</Header>}>
      <SpaceBetween size="m">
        {deployments.error && <Alert type="error" header={t('Deployments could not be listed', 'デプロイを一覧表示できません')}>{deployments.error}</Alert>}
        {deployWrite.error && deployWrite.key === target && <Alert type="error">{deployWrite.error}</Alert>}
        {deployWrite.done && deployWrite.key === target && <Alert type="success">{deployWrite.done}</Alert>}
        <Table items={deployments.key === target ? deployments.items : []} loading={deployments.loading} trackBy="id" variant="embedded" wrapLines columnDefinitions={columns}
          empty={t('No deployments', 'デプロイはありません')}
          pagination={<Pagination currentPageIndex={pager.index + 1} pagesCount={pager.tokens.length} openEnd={!!deployments.nextToken} disabled={deployments.loading}
            ariaLabels={{nextPageLabel: t('Next page', '次のページ'), previousPageLabel: t('Previous page', '前のページ'), pageLabel: n => t('Page ', 'ページ ') + n}}
            onChange={e => turn(e.detail.currentPageIndex - 1)}/>}/>
        <form onSubmit={e => {e.preventDefault(); const input = deploymentInput(application, group, bucket, key, bundle);
          writeDeployment(() => codeDeployCall(request, region, 'CreateDeployment', input), t('Deployment created', 'デプロイを作成しました'));}}>
          <SpaceBetween size="s">
            <FormField label={t('Revision S3 bucket', 'リビジョンの S3 バケット')} description={t('Stored only; the object is never read.', '保存されるだけで、オブジェクトは読み取られません。')}>
              <Input value={bucket} disabled={deployBusy} onChange={e => setBucket(e.detail.value)}/></FormField>
            <FormField label={t('Revision S3 key', 'リビジョンの S3 キー')}><Input value={key} disabled={deployBusy} onChange={e => setKey(e.detail.value)}/></FormField>
            <FormField label={t('Bundle type', 'バンドルタイプ')}><Select selectedOption={{value: bundle, label: bundle}} disabled={deployBusy}
              options={bundleTypes.map(value => ({value, label: value}))} onChange={e => setBundle(e.detail.selectedOption.value)}/></FormField>
            <Button formAction="submit" variant="primary" disabled={deployBusy || !validRevision(bucket, key)}>{t('Create deployment', 'デプロイを作成')}</Button>
          </SpaceBetween>
        </form>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
