import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {clusterFacts, eksPanelCall, latest, pageTokens, scopeText} from './eks-clusters.mjs';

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

// useRecord describes the selected resource; a new selection clears the old
// record at once and drops any answer for it.
function useRecord(request, region, operation, input, key) {
  const [state, setState] = useState({record: null, error: null, loading: false});
  const loader = useRef(latest());
  useEffect(() => {
    if (!key) {loader.current.stop(); setState({record: null, error: null, loading: false}); return;}
    setState({record: null, error: null, loading: true});
    loader.current.start(key, signal => eksPanelCall(request, region, operation, input, signal),
      record => setState({record, error: null, loading: false}), error => setState({record: null, error: error.message, loading: false}));
    return () => loader.current.stop();
  }, [key]);
  return state;
}

function Section({title, description, list, columns, selected, onSelect, t, label}) {
  return <Table variant="embedded" items={list.items.map(item => typeof item === 'string' ? {name: item} : item)} loading={list.loading}
    loadingText={t('Loading', '読み込み中')} trackBy={columns[0].id} selectionType={onSelect ? 'single' : undefined}
    selectedItems={selected ? [{name: selected}] : []} isItemDisabled={() => list.loading}
    onSelectionChange={({detail}) => onSelect?.(detail.selectedItems[0]?.name ?? '')} ariaLabels={{selectionGroupLabel: label, itemSelectionLabel: (_, item) => item.name}}
    columnDefinitions={columns} empty={list.error ? <Alert type="error">{list.error}</Alert> : <Box>{t('None', 'なし')}</Box>}
    header={<Header variant="h3" description={description} actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" ariaLabel={t('Refresh ', '再読み込み: ') + title} disabled={list.loading} onClick={list.refresh}/>
      <Pager list={list} t={t}/></SpaceBetween>}>{title}</Header>}/>;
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
      'DescribeCluster で読み取った内容です。ステータスは読み取り時に評価されます。')}>{cluster}</Header>}>
      {detail.loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
        : detail.error ? <Alert type="error">{detail.error}</Alert> : facts && <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: facts.status},
          {label: t('Kubernetes version', 'Kubernetes バージョン'), value: facts.version},
          {label: t('Authentication mode', '認証モード'), value: facts.mode},
          {label: t('Endpoint access', 'エンドポイントアクセス'), value: facts.endpoint},
          {label: t('Cluster IAM role', 'クラスター IAM ロール'), value: <span className="catalog-key">{facts.roleArn}</span>},
          {label: t('Created', '作成日時'), value: facts.createdAt},
          {label: t('Kubernetes API server', 'Kubernetes API サーバー'), value: t('None in the simulator', 'シミュレーターにはありません')},
        ]}/>}
    </Container>
    <Container header={<Header variant="h2" description={t('Managed node groups are metadata; no EC2 instances are launched.',
      'マネージド型ノードグループはメタデータです。EC2 インスタンスは起動されません。')}>{t('Node groups', 'ノードグループ')}</Header>}>
      <SpaceBetween size="m">
        <Section title={t('Node groups', 'ノードグループ')} list={nodegroups} t={t} selected={nodegroup} onSelect={setNodegroup}
          label={t('Node groups', 'ノードグループ')} columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160}]}/>
        {nodegroup && (group.loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>
          : group.error ? <Alert type="error">{group.error}</Alert> : group.record && <KeyValuePairs columns={3} items={[
            {label: t('Status', 'ステータス'), value: group.record.status},
            {label: t('Desired size', '希望サイズ'), value: String(group.record.scalingConfig?.desiredSize ?? '')},
            {label: t('Instance types', 'インスタンスタイプ'), value: (group.record.instanceTypes ?? []).join(', ')},
          ]}/>)}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('Access entries and their access policies are stored; no Kubernetes request is evaluated against them.',
      'アクセスエントリーとアクセスポリシーは保存されますが、Kubernetes リクエストの評価には使われません。')}>{t('Access entries', 'アクセスエントリー')}</Header>}>
      <SpaceBetween size="m">
        <Section title={t('Access entries', 'アクセスエントリー')} list={entries} t={t} selected={principal} onSelect={setPrincipal}
          label={t('Access entries', 'アクセスエントリー')} columns={[{id: 'name', header: t('Principal ARN', 'プリンシパル ARN'), cell: item => item.name, minWidth: 240}]}/>
        {principal && <Section title={t('Associated access policies', '関連付けられたアクセスポリシー')} list={policies} t={t}
          columns={[{id: 'policyArn', header: t('Policy', 'ポリシー'), cell: item => item.policyArn.split('/').pop(), minWidth: 200},
            {id: 'scope', header: t('Scope', 'スコープ'), cell: item => scopeText(item.accessScope), minWidth: 160}]}/>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}

// EKSClusters lists the clusters of the Region and shows one selected cluster
// with its node groups and access entries.
export default function EKSClusters({region, request}) {
  const {t} = useLocale();
  const clusters = usePagedList(request, region, 'ListClusters', {}, 'clusters');
  const [cluster, setCluster] = useState('');
  return <SpaceBetween size="l">
    <Container>
      <Section title={t('Clusters', 'クラスター')} list={clusters} t={t} selected={cluster} onSelect={setCluster}
        label={t('Clusters', 'クラスター')} columns={[{id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160}]}/>
    </Container>
    {cluster && <ClusterDetail key={cluster} request={request} region={region} cluster={cluster} t={t}/>}
  </SpaceBetween>;
}
