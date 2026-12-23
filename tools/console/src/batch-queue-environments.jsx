import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import LiveRegion from '@cloudscape-design/components/live-region';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {choices, entry, maxEnvironments, moved, readQueues, sameOrder, savedOrder, saveOrder} from './batch-queue-environments.mjs';

// Chooses the compute environments of a job queue and the order in which jobs
// try them. Changes stay here until they are saved.
export default function BatchQueueEnvironments({region, request, t}) {
  const [lists, setLists] = useState(null), [queue, setQueue] = useState(null), [order, setOrder] = useState([]);
  const [selected, setSelected] = useState(''), [adding, setAdding] = useState(''), [moveText, setMoveText] = useState('');
  const [busy, setBusy] = useState(false), [error, setError] = useState(''), [notice, setNotice] = useState('');
  const pending = useRef(null);

  function choose(next, environments) {
    setQueue(next); setOrder(savedOrder(next, environments)); setSelected(''); setAdding(''); setMoveText('');
  }
  // Reads both lists, after a write when there is one. The late answer of a
  // panel that is gone is dropped.
  async function read(write) {
    const handle = new AbortController(), current = () => pending.current === handle;
    pending.current?.abort(); pending.current = handle;
    setBusy(true); setError(''); setNotice('');
    let saved = false;
    try {
      if (write) { await write(); saved = true; }
      if (!current()) return;
      const found = await readQueues(request, region, handle.signal);
      if (!current()) return;
      setLists(found);
      choose(found.queues.find(item => item.jobQueueArn === queue?.jobQueueArn) ?? found.queues[0] ?? null, found.environments);
      if (saved) setNotice(t('The compute environments of the queue were saved.', 'キューのコンピューティング環境を保存しました。'));
    } catch (cause) {
      if (current()) setError((saved ? t('The order was saved, but could not be read again. ', '順序は保存されましたが、再取得できませんでした。') : '') + cause.message);
    } finally { if (current()) setBusy(false); }
  }
  useEffect(() => { read(); return () => { pending.current?.abort(); pending.current = null; }; }, [request, region]);

  const at = order.findIndex(item => item.arn === selected), full = order.length >= maxEnvironments;
  const offered = lists ? choices(lists.environments, order).map(item => ({value: item.computeEnvironmentArn, label: item.computeEnvironmentName})) : [];
  const nothing = (!queue || sameOrder(order, savedOrder(queue, lists.environments))) && t('There are no changes.', '変更はありません。');
  const unsavable = nothing || !order.length && t('A queue needs at least one environment.', 'キューには1つ以上の環境が必要です。');
  function edit(next, text) { setOrder(next); setNotice(''); setMoveText(text); }
  function move(by) {
    const {name} = order[at];
    edit(moved(order, selected, by), name + ': ' + (at + by + 1) + ' / ' + order.length);
  }
  function add() {
    const item = entry(lists.environments.find(environment => environment.computeEnvironmentArn === adding));
    edit([...order, item], t('Added: ', '追加しました: ') + item.name); setSelected(item.arn); setAdding('');
  }
  function remove() { edit(order.filter(item => item.arn !== selected), t('Removed: ', '削除しました: ') + order[at].name); setSelected(''); }
  // A button that is loading, or disabled with a reason, keeps the keyboard focus.
  const action = (label, reason, onClick) => <Button disabled={busy || !!reason} disabledReason={reason || undefined} onClick={onClick}>{label}</Button>;
  const none = at < 0 && t('Select a compute environment first.', '先にコンピューティング環境を選択してください。');
  const heading = t('Compute environments of a job queue', 'ジョブキューのコンピューティング環境');

  return <Container header={<Header variant="h2" description={t('A job runs in the first environment of the list that can take it.', 'ジョブは、一覧の先頭から見て最初に受け入れ可能な環境で実行されます。')}
    actions={<Button iconName="refresh" loading={busy} onClick={() => read()}>{t('Refresh', '更新')}</Button>}>{heading}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      <FormField label={t('Job queue', 'ジョブキュー')} controlId="batch-queue">
        <Select disabled={busy || !lists?.queues.length} placeholder={t('No job queue', 'ジョブキューはありません')}
          selectedOption={queue && {value: queue.jobQueueArn, label: queue.jobQueueName}} options={(lists?.queues ?? []).map(item => ({value: item.jobQueueArn, label: item.jobQueueName}))}
          onChange={event => { setNotice(''); choose(lists.queues.find(item => item.jobQueueArn === event.detail.selectedOption.value), lists.environments); }}/>
      </FormField>
      <SelectableTable label={heading} rowName={item => item.name} items={order} trackBy="arn" variant="embedded" wrapLines loading={!lists && busy}
        loadingText={t('Loading compute environments', 'コンピューティング環境を読み込み中')} empty={t('No compute environments', 'コンピューティング環境はありません')}
        selectedItems={order.filter(item => item.arn === selected)} onSelectionChange={event => setSelected(event.detail.selectedItems[0].arn)} isItemDisabled={() => busy}
        columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => (order.indexOf(item) + 1) + '. ' + item.name},
          {id: 'usable', header: t('Takes jobs', 'ジョブの受け入れ'), minWidth: 150, cell: item => item.usable ? t('Yes', '可能') :
            t('No: ', '不可: ') + (item.status ? item.state + ', ' + item.status + (item.status !== 'VALID' && item.reason ? ' (' + item.reason + ')' : '') : t('it does not exist', '存在しません'))}]}/>
      <SpaceBetween direction="horizontal" size="xs">
        {action(t('Move up', '上へ移動'), none || at === 0 && t('It is already the first.', 'すでに先頭です。'), () => move(-1))}
        {action(t('Move down', '下へ移動'), none || at === order.length - 1 && t('It is already the last.', 'すでに末尾です。'), () => move(1))}
        {action(t('Remove', '削除'), none, remove)}
      </SpaceBetween>
      <LiveRegion hidden>{moveText}</LiveRegion>
      <FormField label={t('Add a compute environment', 'コンピューティング環境を追加')} controlId="batch-queue-add"
        description={t('Only ENABLED and VALID environments are listed. A queue has at most three.', 'ENABLED かつ VALID の環境だけを表示します。キューに設定できる環境は最大3つです。')}>
        <Select disabled={busy || !queue || full || !offered.length} options={offered} selectedOption={offered.find(option => option.value === adding) ?? null}
          placeholder={full ? t('The queue has three environments', '3つの環境が設定されています') : offered.length ? t('Choose an environment', '環境を選択') : t('No other usable environment', 'ほかに使用できる環境はありません')}
          onChange={event => setAdding(event.detail.selectedOption.value)}/>
      </FormField>
      <SpaceBetween direction="horizontal" size="xs">
        {action(t('Add', '追加'), !adding && t('Choose an environment first.', '先に環境を選択してください。'), add)}
        {action(t('Discard changes', '変更を破棄'), nothing, () => choose(queue, lists.environments))}
        <Button variant="primary" loading={busy && !!lists} disabled={!!unsavable} disabledReason={unsavable || undefined}
          onClick={() => read(() => saveOrder(request, region, queue, order))}>{t('Save order', '順序を保存')}</Button>
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}
