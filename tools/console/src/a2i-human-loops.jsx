import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {currentToken, firstPager, listFlows, loopCall, loopDetail, loopPage, nextPager, previousPager, startInput} from './a2i-human-loops.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// One human loop: its description and the Stop and Delete actions. The parent
// mounts it with key={name}, so a new selection is a new instance: an earlier
// load is aborted and never shown under another loop, and Stop and Delete
// always send this instance's name.
function LoopDetail({t, region, request, name, onChanged, onPending}) {
  const [detail, setDetail] = useState(null);
  const [loadError, setLoadError] = useState(''), [actionError, setActionError] = useState(''), [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoadError('');
    loopCall(request, region, 'DescribeHumanLoop', {HumanLoopName: name}, controller.signal)
      .then(body => { if (!controller.signal.aborted) setDetail(loopDetail(body)); })
      .catch(cause => { if (!controller.signal.aborted) { setDetail(null); setLoadError(cause.message); } });
    return () => controller.abort();
  }, [request, region, name, revision]);
  async function act(operation, done) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setActionError(''); setNotice('');
    try {
      await loopCall(request, region, operation, {HumanLoopName: name}, controller.signal);
      if (controller.signal.aborted) return;
      setNotice(done); setRevision(value => value + 1); onChanged(operation === 'DeleteHumanLoop');
    } catch (cause) { if (!controller.signal.aborted) setActionError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  return <SpaceBetween size="s">
    <Header variant="h3" actions={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy || detail?.status !== 'InProgress'} onClick={() => act('StopHumanLoop', t('Human loop stopped.', 'ヒューマンループを停止しました。'))}>{t('Stop', '停止')}</Button>
      <Button disabled={busy || !detail || detail.status === 'InProgress'} onClick={() => act('DeleteHumanLoop', t('Human loop deleted.', 'ヒューマンループを削除しました。'))}>{t('Delete', '削除')}</Button>
    </SpaceBetween>}>{exact(name)}</Header>
    {loadError && <Alert type="error">{loadError}</Alert>}
    {actionError && <Alert type="error">{actionError}</Alert>}
    {notice && <Alert type="success">{notice}</Alert>}
    {detail && <SpaceBetween size="xxs">
      <div>{t('Status', '状態')}: {detail.status}</div>
      <div>{t('Created', '作成日時')}: {detail.created}</div>
      <div>{t('Output', '出力')}: {detail.output ? exact(detail.output) : t('None until the team operator completes the loop', 'チームのオペレーターが完了させるまでありません')}</div>
    </SpaceBetween>}
  </SpaceBetween>;
}

// The human loops of one flow definition, with paging and a start form.
// Mounted with key={flow.arn}: a load for another flow is never shown here.
function FlowLoops({t, region, request, flow, onPending}) {
  const [pager, setPager] = useState(firstPager());
  const [items, setItems] = useState([]), [next, setNext] = useState(undefined);
  const [selected, setSelected] = useState(null);
  const [error, setError] = useState(''), [startError, setStartError] = useState(''), [notice, setNotice] = useState('');
  const [loading, setLoading] = useState(true), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const [name, setName] = useState(''), [content, setContent] = useState('{}');
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    loopCall(request, region, 'ListHumanLoops', {FlowDefinitionArn: flow.arn, NextToken: currentToken(pager)}, controller.signal).then(body => {
      if (controller.signal.aborted) return;
      const page = loopPage(body);
      setItems(page.items); setNext(page.next);
    }).catch(cause => { if (!controller.signal.aborted) setError(cause.message); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, flow.arn, pager, revision]);
  async function start() {
    if (active.current) return;
    const built = startInput(flow.arn, name, content);
    if (built.error) {
      setStartError(built.error === 'name' ? t('Enter 1 to 63 lowercase letters, digits and hyphens, starting and ending with a letter or digit.', '小文字英数字とハイフンで 1〜63 文字を入力してください。先頭と末尾は英数字にしてください。')
        : t('The input must be one JSON value.', '入力は 1 つの JSON 値にしてください。'));
      return;
    }
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setStartError(''); setNotice('');
    try {
      const body = await loopCall(request, region, 'StartHumanLoop', built.input, controller.signal);
      if (controller.signal.aborted) return;
      setNotice(t('Started ', '開始しました: ') + (body.HumanLoopArn ?? built.input.HumanLoopName)); setRevision(value => value + 1);
    } catch (cause) { if (!controller.signal.aborted) setStartError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  return <SpaceBetween size="m">
    {error && <Alert type="error">{error}</Alert>}
    <SelectableTable label={t('Human loops', 'ヒューマンループ')} rowName={item => item.name} loading={loading} loadingText={t('Loading', '読み込み中')} items={items} trackBy="name"
      selectedItems={items.filter(item => item.name === selected)} onSelectionChange={({detail}) => setSelected(detail.selectedItems[0]?.name ?? null)}
      empty={t('No human loops', 'ヒューマンループはありません')}
      header={<Header variant="h3" counter={'(' + items.length + (next ? '+' : '') + ')'} description={<code>ListHumanLoops</code>} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button disabled={pager.index === 0 || loading} onClick={() => setPager(previousPager(pager))}>{t('Previous', '前へ')}</Button>
        <Button disabled={!next || loading} onClick={() => setPager(nextPager(pager, next))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Human loops', 'ヒューマンループ')}</Header>}
      columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
        {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: item => item.status},
        {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: item => item.created}]}/>
    {selected && <LoopDetail key={selected} t={t} region={region} request={request} name={selected} onPending={onPending}
      onChanged={removed => { if (removed) setSelected(null); setRevision(value => value + 1); }}/>}
    <Header variant="h3">{t('Start a human loop', 'ヒューマンループを開始')}</Header>
    {startError && <Alert type="error">{startError}</Alert>}
    {notice && <Alert type="success">{notice}</Alert>}
    <FormField label={t('Human loop name', 'ヒューマンループ名')}><Input value={name} onChange={({detail}) => setName(detail.value)}/></FormField>
    <FormField label={t('Input content (JSON)', '入力内容（JSON）')}><Textarea value={content} onChange={({detail}) => setContent(detail.value)}/></FormField>
    <Button variant="primary" disabled={busy} onClick={start}>{t('Start human loop', 'ヒューマンループを開始')}</Button>
  </SpaceBetween>;
}

// Flow definitions and their human loops. A loop is completed only by the
// team operator's synthetic reviewer, which is not part of this console.
export default function A2IHumanLoops({region, request, onPending}) {
  const {t} = useLocale();
  const [flows, setFlows] = useState([]), [truncated, setTruncated] = useState(false);
  const [flow, setFlow] = useState(null);
  const [error, setError] = useState(''), [loading, setLoading] = useState(true), [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listFlows(request, region, controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setFlows(result.flows); setTruncated(result.truncated);
    }).catch(cause => { if (!controller.signal.aborted) setError(cause.message); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, revision]);
  return <Container header={<Header variant="h2" description={t('Human loops of custom-task flow definitions. No worker portal exists: a loop stays InProgress until the team operator completes it with synthetic reviewer answers, which writes output.json to the flow definition\'s S3 output path.',
    'カスタムタスクのフロー定義のヒューマンループです。ワーカーポータルはなく、チームのオペレーターが合成レビュー回答で完了させるまで InProgress のままです。完了するとフロー定義の S3 出力先に output.json が書き込まれます。')}
    actions={<Button iconName="refresh" ariaLabel={t('Refresh', '更新')} onClick={() => setRevision(value => value + 1)}/>}>{t('Augmented AI human loops', 'Augmented AI ヒューマンループ')}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error">{error}</Alert>}
      {truncated && <Alert type="info">{t('Only the first 20 pages of flow definitions are shown.', 'フロー定義は最初の 20 ページだけを表示しています。')}</Alert>}
      <SelectableTable label={t('Flow definitions', 'フロー定義')} rowName={item => item.name}
        loading={loading} loadingText={t('Loading', '読み込み中')} items={flows} trackBy="arn"
        selectedItems={flows.filter(item => item.arn === flow?.arn)} onSelectionChange={({detail}) => setFlow(detail.selectedItems[0] ?? null)}
        empty={t('No flow definitions', 'フロー定義はありません')}
        header={<Header variant="h3" counter={'(' + flows.length + ')'} description={<code>ListFlowDefinitions</code>}>{t('Flow definitions', 'フロー定義')}</Header>}
        columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
          {id: 'status', header: t('Status', '状態'), minWidth: 100, cell: item => item.status},
          {id: 'arn', header: 'ARN', minWidth: 260, cell: item => exact(item.arn)}]}/>
      {flow && <FlowLoops key={flow.arn} t={t} region={region} request={request} flow={flow} onPending={onPending}/>}
    </SpaceBetween>
  </Container>;
}
