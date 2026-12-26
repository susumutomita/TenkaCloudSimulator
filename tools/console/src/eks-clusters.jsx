import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {clusterFacts, eksPanelCall, fargateProfileInput, kubernetesPaths, kubernetesRead, kubernetesRows, kubernetesToken, latest,
  namespaceRow, pageTokens, podRow, scopeText, selectorText} from './eks-clusters.mjs';

// usePagedList reads one page of a list operation. Each list keeps its own
// tokens, error and loading state; changing the input starts at page one and
// abandons any read still running for the previous input.
function usePagedList(request, region, operation, input, key) {
  const [state, setState] = useState({tokens: [''], index: 0, items: [], next: '', error: null, loading: true});
  const loader = useRef(latest());
  function read(tokens, index) {
    setState(s => ({...s, tokens, index, items: [], next: '', error: null, loading: true}));
    loader.current.start(key + '#' + index, signal => eksPanelCall(request, region, operation, {...input, nextToken: tokens[index]}, signal),
      page => setState({tokens: pageTokens(tokens, index, page.nextToken), index, items: page.items, next: page.nextToken, error: null, loading: false}),
      error => setState({tokens, index, items: [], next: '', error: error.message, loading: false}));
  }
  useEffect(() => {read([''], 0); return () => loader.current.stop();}, [key]);
  return {...state, refresh: () => read(state.tokens, state.index),
    nextPage: () => state.next && read(state.tokens, state.index + 1),
    previousPage: () => state.index > 0 && read(state.tokens, state.index - 1)};
}

function Pager({list, t}) {
  return <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={list.loading || list.index === 0} onClick={list.previousPage}>{t('Previous page', '前のページ')}</Button>
    <Box padding={{top: 'xxs'}}>{t('Page ', 'ページ ') + (list.index + 1)}</Box>
    <Button disabled={list.loading || !list.next} onClick={list.nextPage}>{t('Next page', '次のページ')}</Button>
  </SpaceBetween>;
}

// useRead reads what key names; a new key clears the old record at once and
// drops any answer for it. Without a key there is nothing to read.
function useRead(load, key) {
  const [state, setState] = useState({record: null, error: null, status: 0, loading: false});
  const [revision, setRevision] = useState(0);
  const loader = useRef(latest());
  useEffect(() => {
    if (!key) {loader.current.stop(); setState({record: null, error: null, status: 0, loading: false}); return;}
    setState({record: null, error: null, status: 0, loading: true});
    loader.current.start(key, load, record => setState({record, error: null, status: 0, loading: false}),
      error => setState({record: null, error: error.message, status: error.status ?? 0, loading: false}));
    return () => loader.current.stop();
  }, [key, revision]);
  return {...state, refresh: () => setRevision(value => value + 1)};
}

// useRecord describes the selected resource.
function useRecord(request, region, operation, input, key) {
  return useRead(signal => eksPanelCall(request, region, operation, input, signal), key);
}

function Section({title, description, actions, list, columns, selected, onSelect, t}) {
  return <SelectableTable label={title} rowName={item => item.name} selectable={!!onSelect}
    variant="embedded" items={list.items.map(item => typeof item === 'string' ? {name: item} : item)} loading={list.loading}
    loadingText={t('Loading', '読み込み中')} trackBy={columns[0].id}
    selectedItems={selected ? [{name: selected}] : []} isItemDisabled={() => list.loading}
    onSelectionChange={({detail}) => onSelect?.(detail.selectedItems[0]?.name ?? '')}
    columnDefinitions={columns} empty={list.error ? <Alert type="error">{list.error}</Alert> : <Box>{t('None', 'なし')}</Box>}
    header={<Header variant="h3" description={description} actions={<SpaceBetween direction="horizontal" size="xs">
      {actions}<Button iconName="refresh" ariaLabel={t('Refresh ', '再読み込み: ') + title} disabled={list.loading} onClick={list.refresh}/>
      {list.nextPage && <Pager list={list} t={t}/>}</SpaceBetween>}>{title}</Header>}/>;
}

const emptySelector = {namespace: '', labels: ''};
const emptyProfile = {name: '', role: '', subnets: '', selectors: [emptySelector]};

// FargateProfiles lists the profiles of a cluster and creates and deletes them.
function FargateProfiles({request, region, cluster, t}) {
  const profiles = usePagedList(request, region, 'ListFargateProfiles', {cluster}, 'fp:' + cluster);
  const [profile, setProfile] = useState('');
  const shown = useRecord(request, region, 'DescribeFargateProfile', {cluster, profile}, profile && cluster + '/' + profile);
  const [dialog, setDialog] = useState('');
  const [form, setForm] = useState(emptyProfile);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const refresh = () => {profiles.refresh(); shown.refresh();};
  const open = kind => {setError(''); setNotice(''); setDialog(kind);};
  const close = () => {if (!saving) setDialog('');};
  async function send(operation, input, done) {
    setSaving(true); setError('');
    try {
      const {fargateProfileName} = await eksPanelCall(request, region, operation, input());
      setDialog(''); setNotice(done(fargateProfileName)); refresh();
    } catch (error) {setError(error.message);} finally {setSaving(false);}
  }
  const create = () => send('CreateFargateProfile', () => ({cluster, create: fargateProfileInput(form)}), name => {
    setForm(emptyProfile); setProfile(name);
    return t('Creation of the Fargate profile started: ', 'Fargate プロファイルの作成を開始しました: ') + name;
  });
  const remove = () => send('DeleteFargateProfile', () => ({cluster, profile}), name => {
    setProfile('');
    return t('Deletion of the Fargate profile started. Refresh the list to see when it is gone: ', 'Fargate プロファイルの削除を開始しました。一覧を再読み込みすると、削除の完了を確認できます: ') + name;
  });
  const field = (key, label, constraint) => <FormField label={label} constraintText={constraint}>
    <Input value={form[key]} disabled={saving} onChange={({detail}) => setForm(old => ({...old, [key]: detail.value}))}/></FormField>;
  const change = (index, value) => setForm(old => ({...old, selectors: old.selectors.map((item, i) => i === index ? {...item, ...value} : item)}));
  const footer = (label, run) => <SpaceBetween direction="horizontal" size="s"><Button disabled={saving} onClick={close}>{t('Cancel', 'キャンセル')}</Button>
    <Button variant="primary" loading={saving} onClick={run}>{label}</Button></SpaceBetween>;
  const record = shown.record;
  return <Container header={<Header variant="h2" description={t('A Pod runs on Fargate when it matches a selector of an ACTIVE profile as it is created.',
    '作成時に ACTIVE のプロファイルのセレクターと一致した Pod が、Fargate で動きます。')}>{t('Fargate profiles', 'Fargate プロファイル')}</Header>}>
    <SpaceBetween size="m">
      {notice && <Alert type="success">{notice}</Alert>}
      <Section title={t('Fargate profiles', 'Fargate プロファイル')} list={{...profiles, refresh}} t={t} selected={profile} onSelect={setProfile}
        actions={<><Button disabled={!profile} onClick={() => open('delete')}>{t('Delete', '削除')}</Button>
          <Button onClick={() => open('create')}>{t('Create Fargate profile', 'Fargate プロファイルを作成')}</Button></>}
        columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160}]}/>
      {profile && (shown.loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
        : shown.error ? <Alert type="error">{shown.error}</Alert> : record && <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: record.status},
          {label: t('Pod selectors', 'Pod セレクター'), value: <span className="catalog-key">{(record.selectors ?? []).map(selectorText).join('; ')}</span>},
          {label: t('Pod execution role', 'Pod 実行ロール'), value: <span className="catalog-key">{record.podExecutionRoleArn}</span>},
          {label: t('Subnets', 'サブネット'), value: (record.subnets ?? []).join(', ') || '-'},
        ]}/>)}
    </SpaceBetween>
    <Modal visible={dialog === 'create'} onDismiss={close} closeAriaLabel={t('Close', '閉じる')} header={t('Create Fargate profile', 'Fargate プロファイルを作成')}
      footer={footer(t('Create', '作成'), create)}>
      <SpaceBetween size="m">
        {field('name', t('Name', '名前'), t('Letters, digits, hyphens and underscores, at most 63 characters.', '英数字、ハイフン、アンダースコア。63 文字まで。'))}
        {field('role', t('Pod execution role ARN', 'Pod 実行ロールの ARN'))}
        {field('subnets', t('Subnet IDs (optional)', 'サブネット ID (任意)'), t('Separated by commas. They are stored as given.', 'カンマ区切り。入力のまま保存します。'))}
        {form.selectors.map((selector, index) => <ColumnLayout key={index} columns={2}>
          <FormField label={t('Namespace of selector ' + (index + 1), 'セレクター ' + (index + 1) + ' の名前空間')} constraintText={t('* and ? are wildcards.', '* と ? はワイルドカードです。')}>
            <Input value={selector.namespace} disabled={saving} onChange={({detail}) => change(index, {namespace: detail.value})}/></FormField>
          <FormField label={t('Labels of selector ' + (index + 1), 'セレクター ' + (index + 1) + ' のラベル')} constraintText={t('Optional: key=value, key=value. A Pod must have all of them.', '任意: key=value, key=value。すべてを持つ Pod が対象です。')}>
            <Input value={selector.labels} disabled={saving} onChange={({detail}) => change(index, {labels: detail.value})}/></FormField>
        </ColumnLayout>)}
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={saving || form.selectors.length >= 5} onClick={() => setForm(old => ({...old, selectors: [...old.selectors, emptySelector]}))}>{t('Add selector', 'セレクターを追加')}</Button>
          <Button disabled={saving || form.selectors.length < 2} onClick={() => setForm(old => ({...old, selectors: old.selectors.slice(0, -1)}))}>{t('Remove last selector', '最後のセレクターを削除')}</Button>
        </SpaceBetween>
        {error && <Alert type="error">{error}</Alert>}
      </SpaceBetween>
    </Modal>
    <Modal visible={dialog === 'delete'} onDismiss={close} closeAriaLabel={t('Close', '閉じる')} header={t('Delete Fargate profile', 'Fargate プロファイルを削除')}
      footer={footer(t('Delete', '削除'), remove)}>
      <SpaceBetween size="m">
        <Box>{t('Fargate profile to delete: ' + profile + '. Its waiting and running Pods stop, and new Pods take their place.',
          '削除するプロファイル: ' + profile + '。待機中と実行中の Pod は止まり、新しい Pod に置き換わります。')}</Box>
        {error && <Alert type="error">{error}</Alert>}
      </SpaceBetween>
    </Modal>
  </Container>;
}

const rowsOf = list => ({...list, items: list.record ?? []});

// Workloads shows the namespaces and Pods of a cluster through its Kubernetes
// API. Only a token signed by a role session opens that API, and the console
// session cannot sign one, so the person brings it. It stays in the state of
// this component, which goes away with the selected cluster.
function Workloads({region, cluster, absent, t}) {
  const [text, setText] = useState('');
  const [session, setSession] = useState(null);
  const [problem, setProblem] = useState('');
  const [namespace, setNamespace] = useState('');
  const [typed, setTyped] = useState('');
  const [selected, setSelected] = useState('');
  const turn = useRef(0);
  const choose = name => {setNamespace(name); setSelected('');};
  const leave = message => {setSession(null); setProblem(message); choose('');};
  function connect() {
    try {
      const token = kubernetesToken(text);
      leave(''); setText(''); setTyped('');
      setSession({token, turn: ++turn.current});
    } catch (error) {setProblem(error.message);}
  }
  // A key names the token by its turn, never by its text.
  const useKubernetes = (path, project, key) => useRead(async signal => {
    try {
      return project(await kubernetesRead(fetch, region, cluster, session.token, path(), signal));
    } catch (error) {
      if (error.status === 401 && !signal.aborted) leave(t('The cluster refused the token (', 'クラスターがトークンを拒否しました (') + error.message + t('). It must be younger than 15 minutes and signed for this cluster, and its role needs an access entry.',
        ')。署名から 15 分以内で、このクラスター向けのトークンが必要です。ロールにはアクセスエントリーが必要です。'));
      throw error;
    }
  }, session && key && session.turn + '/' + key);
  const namespaces = useKubernetes(kubernetesPaths.namespaces, body => kubernetesRows(body, namespaceRow), 'namespaces');
  const pods = useKubernetes(() => kubernetesPaths.pods(namespace), body => kubernetesRows(body, podRow), namespace);
  const pod = pods.record?.find(item => item.name === selected);
  const log = useKubernetes(() => kubernetesPaths.log(namespace, pod.name), body => body, pod?.ended && namespace + '/' + pod.uid);
  const logTitle = t('Log', 'ログ');
  return <Container header={<Header variant="h2" description={t('Read from the Kubernetes API of the cluster. The access entry of the role that signed the token decides what is shown.',
    'クラスターの Kubernetes API から読み取ります。表示できる範囲は、トークンに署名したロールのアクセスエントリーが決めます。')}
    actions={session && <Button onClick={() => leave('')}>{t('Discard token', 'トークンを破棄')}</Button>}>{t('Namespaces and Pods', '名前空間と Pod')}</Header>}>
    {absent ? <Box>{t('The cluster has no API server endpoint. It gets one when it is ACTIVE.', 'クラスターに API サーバーエンドポイントがありません。ACTIVE になると表示されます。')}</Box> : <SpaceBetween size="m">
      {problem && <Alert type="error">{problem}</Alert>}
      {!session && <FormField label={t('Token of a role', 'ロールのトークン')} description={<>{t('Run this with the temporary credentials of a local role: ', 'ローカルのロールの一時的な認証情報で実行します: ')}
        <Box variant="code"><span className="catalog-key">{'aws eks get-token --cluster-name ' + cluster + ' --query status.token --output text'}</span></Box></>}
        constraintText={t('This page keeps the token in memory until you discard it or leave the cluster.', 'トークンはこの画面のメモリーだけに置き、破棄するかクラスターを離れると消えます。')}>
        <Input type="password" autoComplete={false} value={text} onChange={({detail}) => setText(detail.value)}/></FormField>}
      {!session && <Button disabled={!text} onClick={connect}>{t('Show namespaces', '名前空間を表示')}</Button>}
      {session && <Section title={t('Namespaces', '名前空間')} list={rowsOf(namespaces)} t={t} selected={namespace} onSelect={choose}
        columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160},
          {id: 'phase', header: t('Phase', 'フェーズ'), cell: item => item.phase, minWidth: 110},
          {id: 'created', header: t('Created', '作成日時'), cell: item => item.created, minWidth: 210}]}/>}
      {session && namespaces.status === 403 && <SpaceBetween size="s">
        <FormField label={t('Namespace', '名前空間')} constraintText={t('A role with a namespace scope cannot list the namespaces. Enter one that its access policy names.',
          'スコープが名前空間のロールは、名前空間を一覧できません。アクセスポリシーにある名前空間を入力します。')}>
          <Input value={typed} onChange={({detail}) => setTyped(detail.value)}/></FormField>
        <Button disabled={!typed} onClick={() => choose(typed.trim())}>{t('Show Pods', 'Pod を表示')}</Button></SpaceBetween>}
      {session && namespace && <Section title={t('Pods in ', 'Pod: ') + namespace} list={rowsOf(pods)} t={t} selected={selected} onSelect={setSelected}
        columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 180},
          {id: 'phase', header: t('Phase', 'フェーズ'), cell: item => item.phase, minWidth: 110},
          {id: 'reason', header: t('Reason', '理由'), cell: item => item.reason || '-', minWidth: 150},
          {id: 'exitCode', header: t('Exit code', '終了コード'), cell: item => item.exitCode || '-', minWidth: 110},
          {id: 'profile', header: t('Fargate profile', 'Fargate プロファイル'), cell: item => item.profile || '-', minWidth: 160},
          {id: 'created', header: t('Created', '作成日時'), cell: item => item.created, minWidth: 210}]}/>}
      {pod && <KeyValuePairs columns={3} items={[
        {label: t('Phase', 'フェーズ'), value: pod.phase},
        {label: t('Reason', '理由'), value: pod.reason || '-'},
        {label: t('Exit code', '終了コード'), value: pod.exitCode || '-'},
        {label: t('Message', 'メッセージ'), value: <span className="catalog-key">{pod.message || '-'}</span>},
        {label: t('Image', 'イメージ'), value: <span className="catalog-key">{pod.image}</span>},
        {label: t('Started / finished', '開始 / 終了'), value: (pod.started || '-') + ' / ' + (pod.finished || '-')},
      ]}/>}
      {pod && <SpaceBetween size="xs">
        <Header variant="h3">{logTitle}</Header>
        {!pod.ended ? <Box>{t('The log is there when the program of the Pod has ended.', 'ログは、Pod のプログラムが終わると表示できます。')}</Box>
          : log.error ? <Alert type="error">{log.error}</Alert>
          : log.record === null ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
          : log.record ? <pre className="catalog-json" role="region" tabIndex={0} aria-label={logTitle}>{log.record}</pre> : <Box>{t('The program wrote nothing.', 'プログラムの出力はありません。')}</Box>}
      </SpaceBetween>}
    </SpaceBetween>}
  </Container>;
}

function ClusterDetail({request, region, cluster, t}) {
  const detail = useRecord(request, region, 'DescribeCluster', {cluster}, cluster);
  const nodegroups = usePagedList(request, region, 'ListNodegroups', {cluster}, 'ng:' + cluster);
  const entries = usePagedList(request, region, 'ListAccessEntries', {cluster}, 'ae:' + cluster);
  const [nodegroup, setNodegroup] = useState('');
  const [principal, setPrincipal] = useState('');
  const group = useRecord(request, region, 'DescribeNodegroup', {cluster, nodegroup}, nodegroup && cluster + '/' + nodegroup);
  const policies = usePagedList(request, region, 'ListAssociatedAccessPolicies', {cluster, principal}, 'ap:' + cluster + '/' + principal);
  const facts = detail.record && clusterFacts(detail.record);
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Read with DescribeCluster. Status is evaluated when the cluster is read.',
      'DescribeCluster で読み取った内容です。ステータスは読み取り時に評価されます。')}
      actions={<Button iconName="refresh" ariaLabel={t('Refresh ', '再読み込み: ') + cluster} disabled={detail.loading} onClick={detail.refresh}/>}>{cluster}</Header>}>
      {detail.loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
        : detail.error ? <Alert type="error">{detail.error}</Alert> : facts && <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: facts.status},
          {label: t('Kubernetes version', 'Kubernetes バージョン'), value: facts.version},
          {label: t('Authentication mode', '認証モード'), value: facts.mode},
          {label: t('Endpoint access', 'エンドポイントアクセス'), value: facts.endpoint},
          {label: t('Cluster IAM role', 'クラスター IAM ロール'), value: <span className="catalog-key">{facts.roleArn}</span>},
          {label: t('Created', '作成日時'), value: facts.createdAt},
          {label: t('API server endpoint', 'API サーバーエンドポイント'), value: <span className="catalog-key">{facts.apiServer}</span>},
        ]}/>}
    </Container>
    <Container header={<Header variant="h2" description={t('Managed node groups are metadata; no EC2 instances are launched.',
      'マネージド型ノードグループはメタデータです。EC2 インスタンスは起動されません。')}>{t('Node groups', 'ノードグループ')}</Header>}>
      <SpaceBetween size="m">
        <Section title={t('Node groups', 'ノードグループ')} list={nodegroups} t={t} selected={nodegroup} onSelect={setNodegroup}
          columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160}]}/>
        {nodegroup && (group.loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
          : group.error ? <Alert type="error">{group.error}</Alert> : group.record && <KeyValuePairs columns={3} items={[
            {label: t('Status', 'ステータス'), value: group.record.status},
            {label: t('Desired size', '希望サイズ'), value: String(group.record.scalingConfig?.desiredSize ?? '')},
            {label: t('Instance types', 'インスタンスタイプ'), value: (group.record.instanceTypes ?? []).join(', ')},
          ]}/>)}
      </SpaceBetween>
    </Container>
    <FargateProfiles request={request} region={region} cluster={cluster} t={t}/>
    <Container header={<Header variant="h2" description={t('The access policies of an entry decide which requests to the Kubernetes API of the cluster its role can make.',
      'アクセスエントリーのロールがクラスターの Kubernetes API に送るリクエストは、関連付けられたアクセスポリシーが許可します。')}>{t('Access entries', 'アクセスエントリー')}</Header>}>
      <SpaceBetween size="m">
        <Section title={t('Access entries', 'アクセスエントリー')} list={entries} t={t} selected={principal} onSelect={setPrincipal}
          columns={[{id: 'name', header: t('Principal ARN', 'プリンシパル ARN'), cell: item => item.name, minWidth: 240}]}/>
        {principal && <Section title={t('Associated access policies', '関連付けられたアクセスポリシー')} list={policies} t={t}
          columns={[{id: 'policyArn', header: t('Policy', 'ポリシー'), cell: item => item.policyArn.split('/').pop(), minWidth: 200},
            {id: 'scope', header: t('Scope', 'スコープ'), cell: item => scopeText(item.accessScope), minWidth: 160}]}/>}
      </SpaceBetween>
    </Container>
    <Workloads region={region} cluster={cluster} absent={!!facts && !facts.apiServer} t={t}/>
  </SpaceBetween>;
}

// EKSClusters lists the clusters of the Region and shows one selected cluster
// with its node groups, Fargate profiles, access entries and Pods.
export default function EKSClusters({region, request}) {
  const {t} = useLocale();
  const clusters = usePagedList(request, region, 'ListClusters', {}, 'clusters');
  const [cluster, setCluster] = useState('');
  return <SpaceBetween size="l">
    <Container>
      <Section title={t('Clusters', 'クラスター')} list={clusters} t={t} selected={cluster} onSelect={setCluster}
        columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160}]}/>
    </Container>
    {cluster && <ClusterDetail key={cluster} request={request} region={region} cluster={cluster} t={t}/>}
  </SpaceBetween>;
}
