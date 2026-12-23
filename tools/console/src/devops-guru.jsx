import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {collectPages, collectionContent, collectionPath, collectionUpdate, detailLoader, errorText, feedbackOptions, guruRequest, insightQuery, insightRows,
  pageTokens, parseBody, severityType, splitNames, statusType, when, writeTarget} from './devops-guru.mjs';

function useGuru(request, region) {
  return useCallback(async (method, path, input, signal) => {
    const {path: target, options} = guruRequest(region, method, path, input);
    const response = await request(target, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
}

// Resource collection: CloudFormation stacks or one tag key, read through every page.
function CollectionSection({call, t}) {
  const [content, setContent] = useState({stacks: [], key: '', values: []});
  const [kind, setKind] = useState('stacks');
  const [names, setNames] = useState('');
  const [key, setKey] = useState('');
  const [error, setError] = useState(null);
  const [notice, setNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  async function work(task) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setError(null); setNotice(null);
    try {
      await task(controller.signal);
    } catch (failure) {
      if (!controller.signal.aborted) setError(failure.message);
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }
  async function load(signal) {
    const read = async kindName => collectPages(token => call('GET', collectionPath(kindName, token), undefined, signal));
    const stacks = await read('AWS_CLOUD_FORMATION');
    const tags = await read('AWS_TAGS');
    setContent(collectionContent([...stacks.pages, ...tags.pages]));
    if (stacks.truncated || tags.truncated) setNotice(t('More entries exist than are shown.', '表示しきれない項目があります。'));
  }
  useEffect(() => {work(load);}, [call]);
  const update = action => work(async signal => {
    await call('PUT', '/resource-collections', collectionUpdate(action, kind, splitNames(names), key), signal);
    setNames('');
    await load(signal);
    setNotice(action === 'ADD' ? t('Added to the resource collection.', 'リソースコレクションに追加しました。') : t('Removed from the resource collection.', 'リソースコレクションから削除しました。'));
  });
  const kinds = [{value: 'stacks', label: t('CloudFormation stacks', 'CloudFormation スタック')}, {value: 'tags', label: t('Tag key and values', 'タグキーと値')}];
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={() => work(load)}>{t('Refresh', '更新')}</Button>}>{t('Resource collection', 'リソースコレクション')}</Header>}>
    <SpaceBetween size="m">
      <Box>{content.key
        ? t('Tag key ', 'タグキー ') + content.key + ': ' + (content.values.length ? content.values.join(', ') : t('(no values)', '（値なし）'))
        : content.stacks.length ? t('Stacks: ', 'スタック: ') + content.stacks.join(', ') : t('No resource collection', 'リソースコレクションはありません')}</Box>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Kind', '種類')}><Select disabled={busy} selectedOption={kinds.find(k => k.value === kind)} options={kinds} onChange={({detail}) => setKind(detail.selectedOption.value)}/></FormField>
        {kind === 'tags' && <FormField label={t('Tag key (Devops-guru- prefix)', 'タグキー（Devops-guru- で始まる）')}><Input value={key} disabled={busy} onChange={({detail}) => setKey(detail.value)}/></FormField>}
        <FormField label={kind === 'stacks' ? t('Stack names (comma separated)', 'スタック名（カンマ区切り）') : t('Tag values (comma separated)', 'タグ値（カンマ区切り）')}>
          <Input value={names} disabled={busy} onChange={({detail}) => setNames(detail.value)}/></FormField>
        <Box margin={{top: 'l'}}><SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={busy || kind === 'stacks' && !splitNames(names).length || kind === 'tags' && !key} onClick={() => update('ADD')}>{t('Add', '追加')}</Button>
          <Button disabled={busy || kind === 'stacks' && !splitNames(names).length || kind === 'tags' && !key} onClick={() => update('REMOVE')}>{t('Remove', '削除')}</Button>
        </SpaceBetween></Box>
      </SpaceBetween>
      {error && <Alert type="error">{error}</Alert>}
      {notice && <Alert type="info">{notice}</Alert>}
    </SpaceBetween>
  </Container>;
}

function InsightsSection({call, t}) {
  const [type, setType] = useState('REACTIVE');
  const [status, setStatus] = useState('ANY');
  const [tokens, setTokens] = useState([undefined]);
  const [index, setIndex] = useState(0);
  const [rows, setRows] = useState([]);
  const [listError, setListError] = useState(null);
  const [listBusy, setListBusy] = useState(false);
  const [chosen, setChosen] = useState([]);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState(null);
  const [actionError, setActionError] = useState(null);
  const [actionNotice, setActionNotice] = useState(null);
  const [writing, setWriting] = useState(false);
  const [option, setOption] = useState(feedbackOptions[0]);
  const [confirm, setConfirm] = useState(false);
  const listing = useRef(null);
  const loader = useMemo(() => detailLoader(async (id, signal) => {
    const described = await call('GET', '/insights/' + encodeURIComponent(id), undefined, signal);
    const recommendations = await call('POST', '/recommendations', {InsightId: id}, signal);
    const events = await collectPages(token => call('POST', '/events', {Filters: {InsightId: id}, ...(token ? {NextToken: token} : {})}, signal));
    const feedback = await call('POST', '/feedback', {InsightId: id}, signal);
    return {id, insight: described.ReactiveInsight || described.ProactiveInsight || {}, recommendations: recommendations.Recommendations || [],
      events: events.pages.flatMap(page => page.Events || []), feedback: feedback.InsightFeedback?.Feedback || ''};
  }), [call]);
  useEffect(() => () => {listing.current?.abort(); loader.select(null);}, [loader]);
  async function list(at, tokenList, signalOwner) {
    listing.current?.abort();
    const controller = signalOwner || new AbortController();
    listing.current = controller; setListBusy(true); setListError(null);
    try {
      const page = await call('POST', '/insights', insightQuery(type, status, tokenList[at]), controller.signal);
      if (listing.current !== controller) return;
      setRows(insightRows(page)); setIndex(at); setTokens(pageTokens(tokenList, at, page.NextToken));
    } catch (failure) {
      if (listing.current === controller && !controller.signal.aborted) setListError(failure.message);
    } finally {
      if (listing.current === controller) {listing.current = null; setListBusy(false);}
    }
  }
  useEffect(() => {select([]); list(0, [undefined]);}, [call, type, status]);
  function select(items) {
    setChosen(items); setDetail(null); setDetailError(null); setActionError(null); setActionNotice(null);
    const id = items[0]?.id || null;
    loader.select(id, setDetail).catch(failure => {if (loader.current() === id) setDetailError(failure.message);});
  }
  const selectedId = chosen[0]?.id || null;
  const target = writeTarget(selectedId, detail);
  async function write(task, message) {
    if (!target || writing) return;
    setWriting(true); setActionError(null); setActionNotice(null);
    try {
      await task(target);
      setActionNotice(message);
    } catch (failure) {
      setActionError(failure.message);
    } finally {
      setWriting(false);
    }
  }
  const sendFeedback = () => write(async id => {
    await call('PUT', '/feedback', {InsightFeedback: {Id: id, Feedback: option}});
    setDetail(current => current && current.id === id ? {...current, feedback: option} : current);
  }, t('Feedback saved.', 'フィードバックを保存しました。'));
  const remove = () => {setConfirm(false); write(async id => {
    await call('DELETE', '/insights/' + encodeURIComponent(id));
    select([]);
    await list(index, tokens);
  }, t('Insight deleted with its recommendations, events and feedback.', 'インサイトを推奨事項、イベント、フィードバックとともに削除しました。'));};
  const typeOptions = [{value: 'REACTIVE', label: t('Reactive', 'リアクティブ')}, {value: 'PROACTIVE', label: t('Proactive', 'プロアクティブ')}];
  const statusOptions = [{value: 'ANY', label: t('Any status', 'すべてのステータス')}, {value: 'ONGOING', label: t('Ongoing', '継続中')}, {value: 'CLOSED', label: t('Closed', '終了')}];
  const insight = detail?.insight;
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={listBusy || writing} onClick={() => list(index, tokens)}>{t('Refresh', '更新')}</Button>}
    description={t('Insights, recommendations and events are operator-supplied synthetic data; the simulator performs no analysis.', 'インサイト、推奨事項、イベントは運用者が与えた合成データです。シミュレーターは分析を行いません。')}>{t('Insights', 'インサイト')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Type', '種類')}><Select disabled={writing} selectedOption={typeOptions.find(o => o.value === type)} options={typeOptions} onChange={({detail}) => setType(detail.selectedOption.value)}/></FormField>
        <FormField label={t('Status', 'ステータス')}><Select disabled={writing} selectedOption={statusOptions.find(o => o.value === status)} options={statusOptions} onChange={({detail}) => setStatus(detail.selectedOption.value)}/></FormField>
      </SpaceBetween>
      <SelectableTable label={t('Insights', 'インサイト')} rowName={item => item.name + ' ' + item.id} items={rows} loading={listBusy} selectedItems={chosen} trackBy="id"
        isItemDisabled={() => writing} onSelectionChange={({detail}) => select(detail.selectedItems)}
        empty={<Box textAlign="center">{t('No insights', 'インサイトはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 200},
          {id: 'severity', header: t('Severity', '重要度'), cell: item => <StatusIndicator type={severityType(item.severity)}>{item.severity}</StatusIndicator>, minWidth: 120},
          {id: 'status', header: t('Status', 'ステータス'), cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>, minWidth: 130},
          {id: 'start', header: t('Started', '開始'), cell: item => item.start, minWidth: 200},
          {id: 'end', header: t('Ended', '終了'), cell: item => item.end || '-', minWidth: 200}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={listBusy || writing || index === 0} onClick={() => list(index - 1, tokens)}>{t('Previous page', '前のページ')}</Button>
        <Button disabled={listBusy || writing || !tokens[index + 1]} onClick={() => list(index + 1, tokens)}>{t('Next page', '次のページ')}</Button>
      </SpaceBetween>
      {listError && <Alert type="error">{listError}</Alert>}
      {detailError && <Alert type="error">{detailError}</Alert>}
      {insight && detail.id === selectedId && <SpaceBetween size="s">
        <Header variant="h3">{insight.Name}</Header>
        <Box>{insight.Description || ''}</Box>
        <Box>{t('Started ', '開始 ') + when(insight.InsightTimeRange?.StartTime) + (insight.InsightTimeRange?.EndTime ? t(', ended ', '、終了 ') + when(insight.InsightTimeRange.EndTime) : '')}</Box>
        <Table items={detail.recommendations} trackBy="Name" header={<Header variant="h3">{t('Recommendations', '推奨事項')}</Header>}
          empty={<Box textAlign="center">{t('No recommendations', '推奨事項はありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), cell: item => item.Name || '-', minWidth: 180},
            {id: 'description', header: t('Description', '説明'), cell: item => item.Description || '-', minWidth: 240},
            {id: 'reason', header: t('Reason', '理由'), cell: item => item.Reason || '-', minWidth: 200}]}/>
        <Table items={detail.events} trackBy="Id" header={<Header variant="h3">{t('Events', 'イベント')}</Header>}
          empty={<Box textAlign="center">{t('No events', 'イベントはありません')}</Box>}
          columnDefinitions={[
            {id: 'time', header: t('Time', '時刻'), cell: item => when(item.Time), minWidth: 200},
            {id: 'name', header: t('Name', '名前'), cell: item => item.Name || '-', minWidth: 180},
            {id: 'class', header: t('Class', '分類'), cell: item => item.EventClass || '-', minWidth: 140},
            {id: 'source', header: t('Source', 'ソース'), cell: item => item.EventSource || '-', minWidth: 180}]}/>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Feedback', 'フィードバック') + (detail.feedback ? ' (' + detail.feedback + ')' : '')}>
            <Select disabled={writing} selectedOption={{value: option, label: option}} options={feedbackOptions.map(value => ({value, label: value}))} onChange={({detail: d}) => setOption(d.selectedOption.value)}/></FormField>
          <Box margin={{top: 'l'}}><SpaceBetween direction="horizontal" size="xs">
            <Button disabled={writing || !target} onClick={sendFeedback}>{t('Send feedback', 'フィードバックを送信')}</Button>
            <Button disabled={writing || !target} onClick={() => setConfirm(true)}>{t('Delete insight', 'インサイトを削除')}</Button>
          </SpaceBetween></Box>
        </SpaceBetween>
      </SpaceBetween>}
      {actionError && <Alert type="error">{actionError}</Alert>}
      {actionNotice && <Alert type="success">{actionNotice}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete insight', 'インサイトを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={remove}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete the insight with its recommendations, events and feedback: ', 'インサイトを推奨事項、イベント、フィードバックとともに削除します: ') + (target || '')}
    </Modal>
  </Container>;
}

export default function DevOpsGuruPanel({region, request}) {
  const {t} = useLocale();
  const call = useGuru(request, region);
  return <SpaceBetween size="l">
    <InsightsSection call={call} t={t}/>
    <CollectionSection call={call} t={t}/>
  </SpaceBetween>;
}
