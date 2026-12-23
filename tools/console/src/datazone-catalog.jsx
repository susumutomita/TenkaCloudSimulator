import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {assetInput, assetTypeInput, changeSetInput, collectPages, decisionInput, domainOptions, domainPath, dzRequest, errorText,
  latestGuard, listingRows, loadInto, newToken, parseBody, projectOptions, requestRows, statusType, subscriptionRequestInput,
  subscriptionRows} from './datazone-catalog.mjs';

const requestColumns = t => [
  {id: 'id', header: t('Request ID', 'リクエスト ID'), cell: item => item.id, minWidth: 150},
  {id: 'status', header: t('Status', '状態'), cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>, minWidth: 120},
  {id: 'listing', header: t('Listing', 'リスティング'), cell: item => item.listing + ' (r' + item.listingRevision + ')', minWidth: 160},
  {id: 'publisher', header: t('Publishing project', '公開プロジェクト'), cell: item => item.publisher, minWidth: 140},
  {id: 'subscriber', header: t('Subscribing project', '購読プロジェクト'), cell: item => item.subscriber, minWidth: 140},
  {id: 'reason', header: t('Reason', '理由'), cell: item => item.reason, minWidth: 160},
  {id: 'comment', header: t('Decision comment', '判断コメント'), cell: item => item.comment || '-', minWidth: 140}];

// Domains, projects, listings, subscription requests and subscriptions of one Region, seen from one
// project the caller owns. Each list keeps its own error and loading state; a load for an earlier
// selection is aborted and its result dropped, and writes use the selection they were started for.
export default function DataZoneCatalog({region, request, onPending}) {
  const {t} = useLocale();
  const [domains, setDomains] = useState([]);
  const [domain, setDomain] = useState(null);
  const [projects, setProjects] = useState([]);
  const [project, setProject] = useState(null);
  const [domainError, setDomainError] = useState(null);
  const [projectError, setProjectError] = useState(null);
  const empty = {rows: [], loading: false, error: null};
  const [listings, setListings] = useState(empty);
  const [incoming, setIncoming] = useState(empty);
  const [outgoing, setOutgoing] = useState(empty);
  const [subscriptions, setSubscriptions] = useState(empty);
  const [incomingStatus, setIncomingStatus] = useState('PENDING');
  const [subscriptionRole, setSubscriptionRole] = useState('owningProjectId');
  const [search, setSearch] = useState('');
  const [pickedListing, setPickedListing] = useState([]);
  const [pickedIncoming, setPickedIncoming] = useState([]);
  const [pickedOutgoing, setPickedOutgoing] = useState([]);
  const [pickedSubscription, setPickedSubscription] = useState([]);
  const [typeName, setTypeName] = useState('');
  const [assetName, setAssetName] = useState('');
  const [assetType, setAssetType] = useState('');
  const [assetDescription, setAssetDescription] = useState('');
  const [assetId, setAssetId] = useState('');
  const [reason, setReason] = useState('');
  const [comment, setComment] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [writing, setWriting] = useState(false);
  const guards = useRef({domains: latestGuard(), projects: latestGuard(), listings: latestGuard(), incoming: latestGuard(), outgoing: latestGuard(), subscriptions: latestGuard()});
  const write = useRef(null);
  const selection = useRef({domain: null, project: null});
  useEffect(() => () => {
    Object.values(guards.current).forEach(g => g.clear());
    if (write.current) {write.current.abort(); write.current = null; onPending(false);}
  }, []);
  const call = useCallback(async (method, route, extra, signal) => {
    const {path, options} = dzRequest(method, route, region, extra);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body, response.headers.get('x-amzn-errortype')));
    return body;
  }, [request, region]);
  const pages = (route, query, signal) => collectPages(token => call('GET', route, {query: {...query, nextToken: token}}, signal));

  const loadDomains = async () => {
    const load = guards.current.domains.begin('domains');
    setDomainError(null);
    try {
      const {pages: read} = await pages('/v2/domains', {}, load.controller.signal);
      if (guards.current.domains.current(load)) setDomains(domainOptions(read));
    } catch (error) {
      if (guards.current.domains.current(load)) setDomainError(error.message);
    }
  };
  const loadProjects = async d => {
    const load = guards.current.projects.begin(d);
    setProjectError(null);
    try {
      const {pages: read} = await pages(domainPath(d) + '/projects', {}, load.controller.signal);
      if (guards.current.projects.current(load)) setProjects(projectOptions(read));
    } catch (error) {
      if (guards.current.projects.current(load)) setProjectError(error.message);
    }
  };
  const section = (name, setter, read) => {
    const load = guards.current[name].begin(name);
    return loadInto(() => read(load.controller.signal), () => guards.current[name].current(load), {
      loading: value => setter(s => ({...s, loading: value})), rows: rows => setter(s => ({...s, rows})), error: error => setter(s => ({...s, error}))});
  };
  const loadListings = (d, text) => section('listings', setListings, async signal => {
    const read = await collectPages(token => call('POST', domainPath(d) + '/listings/search', {body: token ? {searchText: text, nextToken: token} : {searchText: text}}, signal));
    return listingRows(read.pages);
  });
  const loadIncoming = (d, p, status) => section('incoming', setIncoming, async signal => requestRows((await pages(domainPath(d) + '/subscription-requests', {approverProjectId: p, status}, signal)).pages));
  const loadOutgoing = (d, p) => section('outgoing', setOutgoing, async signal => requestRows((await pages(domainPath(d) + '/subscription-requests', {owningProjectId: p, status: 'PENDING'}, signal)).pages));
  const loadSubscriptions = (d, p, role) => section('subscriptions', setSubscriptions, async signal => subscriptionRows((await pages(domainPath(d) + '/subscriptions', {[role]: p}, signal)).pages));
  const loadSections = (d, p) => Promise.all([loadListings(d, search), loadIncoming(d, p, incomingStatus), loadOutgoing(d, p), loadSubscriptions(d, p, subscriptionRole)]);
  const clearSections = () => {
    for (const name of ['listings', 'incoming', 'outgoing', 'subscriptions']) guards.current[name].clear();
    for (const setter of [setListings, setIncoming, setOutgoing, setSubscriptions]) setter(empty);
    setPickedListing([]); setPickedIncoming([]); setPickedOutgoing([]); setPickedSubscription([]);
  };
  useEffect(() => {loadDomains();}, [region]);
  const chooseDomain = option => {
    selection.current = {domain: option.value, project: null};
    setDomain(option); setProject(null); setProjects([]); clearSections();
    loadProjects(option.value);
  };
  const chooseProject = option => {
    selection.current = {domain: domain.value, project: option.value};
    setProject(option); clearSections();
    loadSections(domain.value, option.value);
  };
  // A write runs alone, names the selection it was started for and reloads that selection's lists
  // only if it is still selected when the write ends.
  async function run(work, success) {
    if (write.current || !domain || !project) return;
    const controller = new AbortController();
    const d = domain.value, p = project.value;
    write.current = controller; setWriting(true); onPending(true); setFeedback(null);
    try {
      const message = await work(controller.signal, d, p);
      if (write.current !== controller) return;
      setFeedback({type: 'success', message: message || success});
      // The lists reload, so a row picked before the write no longer names current data.
      setPickedListing([]); setPickedIncoming([]); setPickedOutgoing([]); setPickedSubscription([]);
      if (selection.current.domain === d && selection.current.project === p) loadSections(d, p);
    } catch (error) {
      if (write.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (write.current === controller) {write.current = null; setWriting(false); onPending(false);}
    }
  }
  const selected = Boolean(domain && project);
  const sectionTable = (state, picked, setPicked, title, columns, actions, extra) => <SpaceBetween size="s">
    {state.error && <Alert type="error" header={title + ': ' + t('could not be listed', '一覧できませんでした')}>{state.error}</Alert>}
    <SelectableTable label={title} rowName={row => (row.name || row.listing) + ' ' + row.id}
      items={state.rows} loading={state.loading} selectedItems={picked} trackBy="id" isItemDisabled={() => writing}
      onSelectionChange={({detail}) => setPicked(detail.selectedItems)} columnDefinitions={columns}
      header={<Header variant="h3" counter={'(' + state.rows.length + ')'} actions={actions}>{title}</Header>}
      filter={extra} empty={<Box textAlign="center">{t('No records', 'レコードはありません')}</Box>}/>
  </SpaceBetween>;
  return <Container header={<Header variant="h2" description={t('Subscriptions are records: an approved subscription grants no data access, and no data portal exists.', '購読はレコードです。承認された購読はデータへのアクセスを付与せず、データポータルもありません。')}
    actions={<Button iconName="refresh" disabled={writing} onClick={() => {loadDomains(); if (domain) loadProjects(domain.value); if (selected) loadSections(domain.value, project.value);}}>{t('Refresh', '更新')}</Button>}>
    {t('Catalog and subscriptions', 'カタログと購読')}</Header>}>
    <SpaceBetween size="m">
      {domainError && <Alert type="error" header={t('Domains could not be listed', 'ドメインを一覧できませんでした')}>{domainError}</Alert>}
      {projectError && <Alert type="error" header={t('Projects could not be listed', 'プロジェクトを一覧できませんでした')}>{projectError}</Alert>}
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Domain', 'ドメイン')}><Select selectedOption={domain} options={domains} disabled={writing} placeholder={t('Choose a domain', 'ドメインを選択')}
          onChange={({detail}) => chooseDomain(detail.selectedOption)}/></FormField>
        <FormField label={t('Acting project', '操作するプロジェクト')} description={t('Only the owner of a project acts for it.', 'プロジェクトの所有者だけがそのプロジェクトとして操作できます。')}>
          <Select selectedOption={project} options={projects} disabled={writing || !domain} placeholder={t('Choose a project', 'プロジェクトを選択')}
            onChange={({detail}) => chooseProject(detail.selectedOption)}/></FormField>
      </SpaceBetween>
      {selected && <SpaceBetween size="m">
        <Header variant="h3">{t('Publish from ', '公開元: ') + project.label}</Header>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Asset type name', 'アセットタイプ名')}><Input value={typeName} disabled={writing} onChange={({detail}) => setTypeName(detail.value)}/></FormField>
          <Box margin={{top: 'l'}}><Button disabled={writing || !typeName} onClick={() => run(async (signal, d, p) => {
            await call('POST', domainPath(d) + '/asset-types', {body: assetTypeInput(p, typeName, '')}, signal);
            setAssetType(typeName); setTypeName('');
          }, t('Asset type created', 'アセットタイプを作成しました'))}>{t('Create asset type', 'アセットタイプを作成')}</Button></Box>
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Asset name', 'アセット名')}><Input value={assetName} disabled={writing} onChange={({detail}) => setAssetName(detail.value)}/></FormField>
          <FormField label={t('Asset type', 'アセットタイプ')}><Input value={assetType} disabled={writing} onChange={({detail}) => setAssetType(detail.value)}/></FormField>
          <FormField label={t('Description (optional)', '説明（任意）')}><Input value={assetDescription} disabled={writing} onChange={({detail}) => setAssetDescription(detail.value)}/></FormField>
          <Box margin={{top: 'l'}}><Button disabled={writing || !assetName || !assetType} onClick={() => run(async (signal, d, p) => {
            const created = await call('POST', domainPath(d) + '/assets', {body: assetInput(p, assetName, assetType, assetDescription, newToken())}, signal);
            setAssetId(created.id); setAssetName(''); setAssetDescription('');
            return t('Asset created: ', 'アセットを作成しました: ') + created.id;
          })}>{t('Create asset', 'アセットを作成')}</Button></Box>
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Asset ID', 'アセット ID')}><Input value={assetId} disabled={writing} onChange={({detail}) => setAssetId(detail.value)}/></FormField>
          {['PUBLISH', 'UNPUBLISH'].map(action => <Box key={action} margin={{top: 'l'}}><Button disabled={writing || !assetId} onClick={() => run(async (signal, d) => {
            const changed = await call('POST', domainPath(d) + '/listings/change-set', {body: changeSetInput(action, assetId, newToken())}, signal);
            return changed.listingId + ' r' + changed.listingRevision + ': ' + changed.status;
          })}>{action === 'PUBLISH' ? t('Publish', '公開') : t('Unpublish', '公開停止')}</Button></Box>)}
        </SpaceBetween>
        {sectionTable(listings, pickedListing, setPickedListing, t('Catalog', 'カタログ'), [
          {id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160},
          {id: 'id', header: t('Listing ID', 'リスティング ID'), cell: item => item.id + ' (r' + item.revision + ')', minWidth: 170},
          {id: 'type', header: t('Asset type', 'アセットタイプ'), cell: item => item.type, minWidth: 120},
          {id: 'owner', header: t('Publishing project', '公開プロジェクト'), cell: item => item.owner, minWidth: 150},
          {id: 'description', header: t('Description', '説明'), cell: item => item.description || '-', minWidth: 160}],
        <Button disabled={writing || !pickedListing[0] || !reason} onClick={() => run(async (signal, d, p) => {
          const created = await call('POST', domainPath(d) + '/subscription-requests', {body: subscriptionRequestInput(pickedListing[0].id, p, reason, newToken())}, signal);
          setReason('');
          return t('Subscription request ', '購読リクエスト ') + created.id + ': ' + created.status;
        })}>{t('Request access', 'アクセスを申請')}</Button>,
        <SpaceBetween direction="horizontal" size="s">
          <Input value={search} disabled={writing} placeholder={t('Search text', '検索文字列')} onChange={({detail}) => setSearch(detail.value)}/>
          <Button disabled={writing} onClick={() => loadListings(domain.value, search)}>{t('Search', '検索')}</Button>
          <Input value={reason} disabled={writing} placeholder={t('Reason for the request', '申請理由')} onChange={({detail}) => setReason(detail.value)}/>
        </SpaceBetween>)}
        {sectionTable(incoming, pickedIncoming, setPickedIncoming, t('Incoming requests', '受信したリクエスト'), requestColumns(t),
          <SpaceBetween direction="horizontal" size="xs">
            {['accept', 'reject'].map(decision => <Button key={decision} disabled={writing || pickedIncoming[0]?.status !== 'PENDING'} onClick={() => run(async (signal, d) => {
              await call('PUT', domainPath(d) + '/subscription-requests/' + encodeURIComponent(pickedIncoming[0].id) + '/' + decision, {body: decisionInput(comment)}, signal);
              setComment('');
            }, decision === 'accept' ? t('Request accepted', 'リクエストを承認しました') : t('Request rejected', 'リクエストを却下しました'))}>
              {decision === 'accept' ? t('Accept', '承認') : t('Reject', '却下')}</Button>)}
          </SpaceBetween>,
          <SpaceBetween direction="horizontal" size="s">
            <Select selectedOption={{value: incomingStatus, label: incomingStatus}} disabled={writing} options={['PENDING', 'ACCEPTED', 'REJECTED'].map(value => ({value, label: value}))}
              onChange={({detail}) => {setIncomingStatus(detail.selectedOption.value); setPickedIncoming([]); loadIncoming(domain.value, project.value, detail.selectedOption.value);}}/>
            <Input value={comment} disabled={writing} placeholder={t('Decision comment (optional)', '判断コメント（任意）')} onChange={({detail}) => setComment(detail.value)}/>
          </SpaceBetween>)}
        {sectionTable(outgoing, pickedOutgoing, setPickedOutgoing, t('Pending requests of this project', 'このプロジェクトの保留中リクエスト'), requestColumns(t),
          <Button disabled={writing || !pickedOutgoing[0]} onClick={() => run(async (signal, d) => {
            await call('DELETE', domainPath(d) + '/subscription-requests/' + encodeURIComponent(pickedOutgoing[0].id), {}, signal);
            setPickedOutgoing([]);
          }, t('Request withdrawn', 'リクエストを取り下げました'))}>{t('Withdraw', '取り下げ')}</Button>)}
        {sectionTable(subscriptions, pickedSubscription, setPickedSubscription, t('Subscriptions', '購読'), [
          {id: 'id', header: t('Subscription ID', '購読 ID'), cell: item => item.id, minWidth: 150},
          {id: 'status', header: t('Status', '状態'), cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>, minWidth: 120},
          {id: 'listing', header: t('Listing', 'リスティング'), cell: item => item.listing + ' (r' + item.listingRevision + ')', minWidth: 160},
          {id: 'publisher', header: t('Publishing project', '公開プロジェクト'), cell: item => item.publisher, minWidth: 140},
          {id: 'subscriber', header: t('Subscribing project', '購読プロジェクト'), cell: item => item.subscriber, minWidth: 140}],
        <Button disabled={writing || pickedSubscription[0]?.status !== 'APPROVED' || subscriptionRole !== 'approverProjectId'} onClick={() => run(async (signal, d) => {
          await call('PUT', domainPath(d) + '/subscriptions/' + encodeURIComponent(pickedSubscription[0].id) + '/revoke', {body: {}}, signal);
          setPickedSubscription([]);
        }, t('Subscription revoked', '購読を取り消しました'))}>{t('Revoke', '取り消し')}</Button>,
        <Select selectedOption={{value: subscriptionRole, label: subscriptionRole === 'owningProjectId' ? t('As subscriber', '購読側') : t('As publisher', '公開側')}} disabled={writing}
          options={[{value: 'owningProjectId', label: t('As subscriber', '購読側')}, {value: 'approverProjectId', label: t('As publisher', '公開側')}]}
          onChange={({detail}) => {setSubscriptionRole(detail.selectedOption.value); setPickedSubscription([]); loadSubscriptions(domain.value, project.value, detail.selectedOption.value);}}/>)}
      </SpaceBetween>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
