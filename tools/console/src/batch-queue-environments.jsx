import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import LiveRegion from '@cloudscape-design/components/live-region';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {computeQueues, inOrder, maxEnvironments, moved, newQueueInput, others, readEnvironments, sameOrder, savedOrder, saveOrder, usable} from './batch-queue-environments.mjs';

// Reads the environments at first and again with every new list of queues. The
// late answer of an earlier read, or of a page that is gone, is dropped.
function useEnvironments(request, region, queues) {
  const [state, setState] = useState({environments: null, loading: true, error: ''}), pending = useRef(null);
  const read = useCallback(async () => {
    const handle = new AbortController();
    pending.current?.abort(); pending.current = handle;
    setState(current => ({...current, loading: true, error: ''}));
    let next;
    try { next = {environments: await readEnvironments(request, region, handle.signal), loading: false, error: ''}; }
    catch (cause) { next = {environments: null, loading: false, error: cause.message}; }
    if (pending.current === handle) setState(next);
  }, [request, region]);
  useEffect(() => { read(); return () => { pending.current?.abort(); pending.current = null; }; }, [read, queues]);
  return {...state, read};
}

// A button that is disabled with a reason keeps the keyboard focus. None of
// them submits the form around it.
const Action = ({reason, ...button}) => <Button formAction="none" {...button} disabled={button.disabled || !!reason} disabledReason={reason || undefined}/>;

// Why an environment takes no jobs.
const refusal = (item, t) => item.status ? item.state + ', ' + item.status + (item.status !== 'VALID' && item.statusReason ? ' (' + item.statusReason + ')' : '') : t('it does not exist', '存在しません');

// Chooses up to three environments and the order in which jobs try them.
function EnvironmentOrder({label, environments, order, onChange, disabled, problem, t}) {
  const [selected, setSelected] = useState(''), [adding, setAdding] = useState(''), [said, setSaid] = useState('');
  const rows = inOrder(order, environments), at = order.indexOf(selected), full = order.length >= maxEnvironments;
  const options = others(environments, order).map(item => ({value: item.computeEnvironmentArn, label: item.computeEnvironmentName,
    ...(usable(item) ? {} : {disabled: true, description: t('Takes no jobs: ', 'ジョブの受け入れ不可: ') + refusal(item, t)})}));
  const added = options.find(option => option.value === adding && !option.disabled) ?? null;
  const none = at < 0 && t('Select a compute environment first.', '先にコンピューティング環境を選択してください。');
  function move(by) { onChange(moved(order, selected, by)); setSaid(rows[at].computeEnvironmentName + ': ' + (at + by + 1) + ' / ' + order.length); }
  function add() { onChange([...order, added.value]); setSaid(t('Added: ', '追加しました: ') + added.label); setSelected(added.value); setAdding(''); }
  function remove() { onChange(order.filter(arn => arn !== selected)); setSaid(t('Removed: ', '削除しました: ') + rows[at].computeEnvironmentName); setSelected(''); }
  return <SpaceBetween size="m">
    <SelectableTable label={label} rowName={item => item.computeEnvironmentName} items={rows} trackBy="computeEnvironmentArn" variant="embedded" wrapLines
      empty={t('No compute environments', 'コンピューティング環境はありません')} selectedItems={at < 0 ? [] : [rows[at]]} isItemDisabled={() => !!disabled}
      onSelectionChange={event => setSelected(event.detail.selectedItems[0].computeEnvironmentArn)}
      columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => (order.indexOf(item.computeEnvironmentArn) + 1) + '. ' + item.computeEnvironmentName},
        {id: 'usable', header: t('Takes jobs', 'ジョブの受け入れ'), minWidth: 150, cell: item => usable(item) ? t('Yes', '可能') : t('No: ', '不可: ') + refusal(item, t)}]}/>
    <SpaceBetween direction="horizontal" size="xs">
      <Action disabled={disabled} reason={none || at === 0 && t('It is already the first.', 'すでに先頭です。')} onClick={() => move(-1)}>{t('Move up', '上へ移動')}</Action>
      <Action disabled={disabled} reason={none || at === order.length - 1 && t('It is already the last.', 'すでに末尾です。')} onClick={() => move(1)}>{t('Move down', '下へ移動')}</Action>
      <Action disabled={disabled} reason={none} onClick={remove}>{t('Remove', '削除')}</Action>
    </SpaceBetween>
    <LiveRegion hidden>{said}</LiveRegion>
    <FormField label={t('Add a compute environment', 'コンピューティング環境を追加')} controlId="batch-queue-add" errorText={problem}
      description={t('Only an ENABLED and VALID environment can be added. A queue has at most three.', '追加できるのは ENABLED かつ VALID の環境だけです。キューに設定できる環境は最大3つです。')}>
      <Select disabled={disabled || full || !options.length} options={options} selectedOption={added} onChange={event => setAdding(event.detail.selectedOption.value)}
        placeholder={full ? t('The queue has three environments', '3つの環境が設定されています') : options.some(option => !option.disabled) ? t('Choose an environment', '環境を選択') : t('No other usable environment', 'ほかに使用できる環境はありません')}/>
    </FormField>
    <Action disabled={disabled} reason={!added && t('Choose an environment first.', '先に環境を選択してください。')} onClick={add}>{t('Add', '追加')}</Action>
  </SpaceBetween>;
}

const unread = (error, t) => <Alert type="error" header={t('The compute environments could not be read', 'コンピューティング環境を読み取れませんでした')}>{error}</Alert>;
const reading = t => <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>;

// Changes the order of a listed queue. queues is null until the list of the page
// has answered. A changed order stays here until it is saved or discarded, and
// onDraft tells the page, which then keeps this panel in place.
export default function BatchQueueEnvironments({region, request, t, queues, listError, listing, initial, onDraft, onReload}) {
  const {environments, loading, error: readError} = useEnvironments(request, region, queues);
  const [chosen, setChosen] = useState(''), [draft, setDraft] = useState(null);
  const [saving, setSaving] = useState(false), [error, setError] = useState(''), [notice, setNotice] = useState('');
  const alive = useRef(true);
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);

  const offered = useMemo(() => computeQueues(queues ?? []), [queues]);
  const queue = offered.find(item => item.jobQueueArn === chosen) ?? offered.find(item => item.jobQueueName === initial) ?? offered[0];
  const saved = savedOrder(queue, environments ?? []), order = draft && draft.queue === queue?.jobQueueArn ? draft.order : saved;
  const changed = !!environments && !sameOrder(order, saved), busy = saving || loading || listing;
  useEffect(() => { onDraft(changed); return () => onDraft(false); }, [onDraft, changed]);

  async function save() {
    setSaving(true); setError(''); setNotice('');
    try {
      await saveOrder(request, region, queue, order);
      if (alive.current) await onReload();
      if (alive.current) { setDraft(null); setNotice(t('The compute environments of the queue were saved.', 'キューのコンピューティング環境を保存しました。')); }
    } catch (cause) {
      if (alive.current) setError(cause.message);
    } finally { if (alive.current) setSaving(false); }
  }
  const unchanged = !changed && t('There are no changes.', '変更はありません。');
  const first = t('Save or discard the changes first.', '先に変更を保存または破棄してください。');
  const heading = t('Compute environments of a job queue', 'ジョブキューのコンピューティング環境');
  return <Container header={<Header variant="h2" description={t('A job runs in the first environment of the list that can take it.', 'ジョブは、一覧の先頭から見て最初に受け入れ可能な環境で実行されます。')}
    actions={<Action iconName="refresh" loading={busy} reason={changed && first} onClick={() => { setNotice(''); setError(''); onReload(); }}>{t('Refresh', '更新')}</Action>}>{heading}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      {listError ? <Alert type="error" header={t('The job queues could not be read', 'ジョブキューを読み取れませんでした')}>{listError}</Alert> :
        readError ? unread(readError, t) : !queues || !environments ? reading(t) :
          !queue ? <Box>{t('No job queue uses compute environments.', 'コンピューティング環境を使うジョブキューはありません。')}</Box> : <SpaceBetween size="m">
            <FormField label={t('Job queue', 'ジョブキュー')} controlId="batch-queue"
              constraintText={changed && t('The order is not saved. Save or discard it to use the other actions of this page.', '順序は保存されていません。このページの他の操作を使うには、保存または破棄してください。')}>
              <Select disabled={busy || changed} selectedOption={{value: queue.jobQueueArn, label: queue.jobQueueName}} options={offered.map(item => ({value: item.jobQueueArn, label: item.jobQueueName}))}
                onChange={event => { setNotice(''); setError(''); setChosen(event.detail.selectedOption.value); }}/>
            </FormField>
            <EnvironmentOrder key={queue.jobQueueArn} label={heading} environments={environments} order={order} disabled={busy} t={t}
              onChange={next => { setNotice(''); setDraft({queue: queue.jobQueueArn, order: next}); }}/>
            <SpaceBetween direction="horizontal" size="xs">
              <Action disabled={busy} reason={unchanged} onClick={() => setDraft(null)}>{t('Discard changes', '変更を破棄')}</Action>
              <Action variant="primary" loading={saving} reason={unchanged || !order.length && t('A queue needs at least one environment.', 'キューには1つ以上の環境が必要です。')}
                onClick={save}>{t('Save order', '順序を保存')}</Action>
            </SpaceBetween>
          </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}

// Creates a queue with a name, a priority and its compute environments.
export function BatchQueueForm({region, request, busy, error, onCancel, onCreate, t}) {
  const {environments, loading, error: readError, read} = useEnvironments(request, region);
  const [values, setValues] = useState({jobQueueName: '', priority: '1'}), [order, setOrder] = useState([]), [invalid, setInvalid] = useState([]);
  const valid = field => setInvalid(current => current.filter(item => item !== field));
  function submit(event) {
    event.preventDefault();
    if (busy) return;
    const result = newQueueInput(values, order);
    setInvalid(result.invalid);
    if (result.input) onCreate(result.input);
  }
  const input = (key, label, description, problem, more) => <FormField controlId={'catalog-field-' + key} label={label} description={description} errorText={invalid.includes(key) && problem}>
    <Input value={values[key]} disabled={busy} ariaRequired {...more} onChange={event => { valid(key); setValues(current => ({...current, [key]: event.detail.value})); }}/></FormField>;
  const heading = t('Connected compute environments', '接続されたコンピューティング環境');
  return <form onSubmit={submit}><Form errorText={error || undefined} errorIconAriaLabel={t('Error', 'エラー')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button formAction="none" variant="link" disabled={busy} onClick={onCancel}>{t('Cancel', 'キャンセル')}</Button>
      <Button formAction="submit" variant="primary" loading={busy}>{t('Create', '作成')}</Button>
    </SpaceBetween>}>
    <SpaceBetween size="l">
      <Container header={<Header variant="h2">{t('Job queue settings', 'ジョブキューの設定')}</Header>}>
        <SpaceBetween size="m">
          {input('jobQueueName', t('Job queue name', 'ジョブキュー名'), undefined, t('Use 1 to 128 letters, digits, hyphens or underscores.', '英数字、ハイフン、アンダースコアを1〜128文字で入力してください。'))}
          {input('priority', t('Priority', '優先度'), t('The jobs of the queue with the higher number run first.', '数値が大きいキューのジョブが先に実行されます。'),
            t('Enter a whole number from 0 to 2,147,483,647.', '0〜2,147,483,647の整数を入力してください。'), {inputMode: 'numeric'})}
        </SpaceBetween>
      </Container>
      <Container header={<Header variant="h2" description={t('A job runs in the first environment of the list that can take it.', 'ジョブは、一覧の先頭から見て最初に受け入れ可能な環境で実行されます。')}
        actions={<Action iconName="refresh" loading={loading} disabled={busy} onClick={read}>{t('Refresh', '更新')}</Action>}>{heading}</Header>}>
        {readError ? unread(readError, t) : !environments ? reading(t) :
          <EnvironmentOrder label={heading} environments={environments} order={order} disabled={busy || loading} t={t} onChange={next => { valid('computeEnvironmentOrder'); setOrder(next); }}
            problem={invalid.includes('computeEnvironmentOrder') && t('Add at least one compute environment.', 'コンピューティング環境を1つ以上追加してください。')}/>}
      </Container>
    </SpaceBetween>
  </Form></form>;
}
