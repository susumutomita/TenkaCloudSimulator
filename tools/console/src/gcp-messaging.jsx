import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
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
import Link from '@cloudscape-design/components/link';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {decode, encode, idOf, messaging, targetOf} from './gcp-messaging.mjs';

// Each page describes its data: load reads what it shows, and act runs a
// change and then opens a page.
const pages = {'gcp-pubsub': PubSub, 'gcp-cloud-tasks': CloudTasks, 'gcp-cloud-scheduler': CloudScheduler};

export default function GCPMessagingView({request, scope, service}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const [location, setLocation] = useState(scope.locations?.[0] ?? '');
  const api = useMemo(() => messaging(request, scope, location), [request, scope, location]);
  // shown is the page with the resource it is about and the data that it read.
  const [shown, setShown] = useState({page: 'list'}), [loading, setLoading] = useState(false), [error, setError] = useState('');
  const [removing, setRemoving] = useState(null);
  const pending = useRef(null), loaders = useRef({});

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function open(page, name, change) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError(''); setRemoving(null);
    try {
      const result = await change?.(handle.signal);
      const data = await loaders.current[page](handle.signal, name, result);
      if (pending.current === handle) setShown({page, name, data});
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  useEffect(() => { setShown({page: 'list'}); open('list'); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(scope.project); }, [shell, scope.project]);
  useEffect(() => shell?.registerNavigation(() => open('list')), [shell, api]);

  const Page = pages[service];
  const kit = {t, api, open, loading, loaders: loaders.current, shown,
    show: page => { setError(''); setShown(current => ({...current, page})); },
    back: <Button formAction="none" disabled={loading} onClick={() => open('list')}>{t('Back', '戻る')}</Button>,
    refresh: (page, name) => <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={loading} onClick={() => open(page, name)}/>,
    // remove asks before it deletes.
    remove: (name, warning) => <Button disabled={loading} ariaLabel={t('Delete', '削除') + ' ' + idOf(name)} onClick={() => setRemoving({name, warning})}>{t('Delete', '削除')}</Button>,
  };
  return <ContentLayout header={<Header variant="h1" actions={<Link href={scope.reference}>{t('API reference', 'API リファレンス')}</Link>}>
    {shown.name ? idOf(shown.name) : {'gcp-pubsub': 'Pub/Sub', 'gcp-cloud-tasks': 'Cloud Tasks', 'gcp-cloud-scheduler': 'Cloud Scheduler'}[service]}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(null)} header={t('Delete ', '削除の確認: ') + idOf(removing.name)}
        action={<Button disabled={loading} onClick={() => open('list', undefined, signal => api.call('DELETE', removing.name, signal))}>{t('Delete', '削除')}</Button>}>{removing.warning}</Alert>}
      {scope.locations && shown.page === 'list' && <FormField label={t('Region', 'リージョン')} controlId={service + '-location'}>
        <Select selectedOption={{value: location, label: location}} options={scope.locations.map(value => ({value, label: value}))} disabled={loading}
          onChange={event => setLocation(event.detail.selectedOption.value)}/></FormField>}
      <Page kit={kit}/>
    </SpaceBetween>
  </ContentLayout>;
}

// ResourceForm shows text fields and starts create with their values.
// A field has a key, a label, an initial value and an optional description, options or type.
function ResourceForm({kit, title, fields, submit, create}) {
  const [values, setValues] = useState(() => Object.fromEntries(fields.map(field => [field.key, field.value ?? ''])));
  const set = (key, value) => setValues(current => ({...current, [key]: value}));
  return <form onSubmit={event => { event.preventDefault(); create(values); }}>
    <Form actions={<SpaceBetween direction="horizontal" size="s">{kit.back}<Button variant="primary" formAction="submit" loading={kit.loading}>{submit}</Button></SpaceBetween>}>
      <Container header={<Header variant="h2">{title}</Header>}><SpaceBetween size="m">
        {fields.filter(field => !field.when || field.when(values)).map(({key, label, description, options, value}) => typeof value === 'boolean'
          ? <Checkbox key={key} checked={values[key]} disabled={kit.loading} onChange={event => set(key, event.detail.checked)}>{label}</Checkbox>
          : <FormField key={key} label={label} description={description} controlId={'gcp-messaging-' + key}>
            {options ? <Select selectedOption={options.find(option => option.value === values[key]) ?? null} options={options} disabled={kit.loading} onChange={event => set(key, event.detail.selectedOption.value)}/>
              : <Input value={values[key]} disabled={kit.loading} spellcheck={false} onChange={event => set(key, event.detail.value)}/>}</FormField>)}
      </SpaceBetween></Container>
    </Form>
  </form>;
}

function Resources({title, items, columns, actions, empty, loading}) {
  return <Table items={items ?? []} trackBy={item => item.name ?? item.ackId} loading={loading && !items} wrapLines columnDefinitions={columns.map(([id, header, cell]) => ({id, header, cell, minWidth: 140}))}
    header={<Header variant="h2" counter={items && '(' + items.length + ')'} actions={actions}>{title}</Header>}
    empty={<Box textAlign="center">{empty}</Box>}/>;
}

function PubSub({kit}) {
  const {t, api, open, loading, loaders, shown, show, back, refresh, remove} = kit;
  loaders.list = async signal => ({topics: await api.list(api.parent + '/topics', 'topics', signal), subscriptions: await api.list(api.parent + '/subscriptions', 'subscriptions', signal)});
  loaders.topic = async (signal, name, sent) => ({sent: sent?.messageIds[0]});
  loaders.subscription = async (signal, name, pulled) => ({subscription: await api.call('GET', name, signal), messages: pulled?.receivedMessages ?? []});
  const id = {key: 'id', label: t('ID', 'ID'), description: t('3 to 255 characters. It begins with a letter.', '3～255 文字。英字で始めます。')};
  const {data} = shown;
  if (shown.page === 'createTopic') return <ResourceForm kit={kit} title={t('Create topic', 'トピックを作成')} submit={t('Create', '作成')} fields={[id]}
    create={values => open('list', undefined, signal => api.call('PUT', api.parent + '/topics/' + encodeURIComponent(values.id), signal, {}))}/>;
  if (shown.page === 'createSubscription') return <ResourceForm kit={kit} title={t('Create subscription', 'サブスクリプションを作成')} submit={t('Create', '作成')} fields={[id,
    {key: 'topic', label: t('Topic', 'トピック'), value: data.topics[0]?.name, options: data.topics.map(topic => ({value: topic.name, label: idOf(topic.name)}))},
    {key: 'deadline', label: t('Acknowledgement deadline in seconds', '確認応答期限（秒）'), value: '10'},
    {key: 'filter', label: t('Filter', 'フィルタ'), description: t('Optional, for example attributes.kind = "order"', '省略できます（例: attributes.kind = "order"）')},
    {key: 'ordered', label: t('Order messages with an ordering key', '順序指定キーでメッセージを並べる'), value: false}]}
    create={values => open('list', undefined, signal => api.call('PUT', api.parent + '/subscriptions/' + encodeURIComponent(values.id), signal,
      {topic: values.topic, ackDeadlineSeconds: values.deadline, filter: values.filter, enableMessageOrdering: values.ordered}))}/>;
  if (shown.page === 'topic') return <SpaceBetween size="l">
    {data.sent && <Alert type="success">{t('Published message ', '公開したメッセージ: ') + data.sent}</Alert>}
    <ResourceForm kit={kit} title={t('Publish message', 'メッセージをパブリッシュ')} submit={t('Publish', 'パブリッシュ')} fields={[
      {key: 'body', label: t('Message body', 'メッセージ本文')}, {key: 'key', label: t('Attribute key', '属性のキー')}, {key: 'value', label: t('Attribute value', '属性の値')}, {key: 'ordering', label: t('Ordering key', '順序指定キー')}]}
      create={({body, key, value, ordering}) => open('topic', shown.name, signal => api.call('POST', shown.name + ':publish', signal,
        {messages: [{data: encode(body), ...((key || value) && {attributes: {[key]: value}}), ...(ordering && {orderingKey: ordering})}]}))}/>
  </SpaceBetween>;
  if (shown.page === 'subscription') {
    const pull = signal => api.call('POST', shown.name + ':pull', signal, {maxMessages: 10, returnImmediately: true});
    const {subscription, messages} = data;
    return <SpaceBetween size="l">
      <SpaceBetween direction="horizontal" size="s">{back}<Button variant="primary" loading={loading} onClick={() => open('subscription', shown.name, pull)}>{t('Pull', 'pull')}</Button></SpaceBetween>
      <Container><KeyValuePairs columns={3} items={[
        {label: t('Topic', 'トピック'), value: idOf(subscription.topic)}, {label: t('Acknowledgement deadline', '確認応答期限'), value: subscription.ackDeadlineSeconds + ' s'}, {label: t('Filter', 'フィルタ'), value: subscription.filter || '—'},
        {label: t('Message ordering', 'メッセージの順序指定'), value: subscription.enableMessageOrdering ? t('On', 'オン') : t('Off', 'オフ')},
        {label: t('Dead letter topic', 'デッドレター トピック'), value: subscription.deadLetterPolicy ? idOf(subscription.deadLetterPolicy.deadLetterTopic) : '—'},
        {label: t('Message retention', 'メッセージ保持期間'), value: subscription.messageRetentionDuration}]}/></Container>
      <Resources title={t('Messages', 'メッセージ')} items={messages} loading={loading} empty={t('Choose Pull to receive messages.', '「pull」を選ぶとメッセージを受信します。')} columns={[
        ['id', t('Message ID', 'メッセージ ID'), item => item.message.messageId], ['time', t('Publish time', 'パブリッシュ時刻'), item => item.message.publishTime],
        ['body', t('Message body', 'メッセージ本文'), item => decode(item.message.data)],
        ['attributes', t('Attributes', '属性'), item => Object.entries(item.message.attributes ?? {}).map(pair => pair.join('=')).join(', ') || '—'],
        ['ack', t('Action', '操作'), item => <Button variant="inline-link" disabled={loading} ariaLabel={t('Acknowledge', '確認応答') + ' ' + item.message.messageId} onClick={() => open('subscription', shown.name, async signal => {
          await api.call('POST', shown.name + ':acknowledge', signal, {ackIds: [item.ackId]});
          return {receivedMessages: messages.filter(other => other !== item)};
        })}>{t('Acknowledge', '確認応答')}</Button>]]}/>
    </SpaceBetween>;
  }
  return <SpaceBetween size="l">
    <Resources title={t('Topics', 'トピック')} items={data?.topics} loading={loading} empty={t('No topics.', 'トピックはありません。')}
      actions={<SpaceBetween direction="horizontal" size="xs">{refresh('list')}<Button variant="primary" disabled={loading || !data} onClick={() => show('createTopic')}>{t('Create topic', 'トピックを作成')}</Button></SpaceBetween>} columns={[
        ['id', t('Topic ID', 'トピック ID'), item => <Button variant="inline-link" onClick={() => open('topic', item.name)}>{idOf(item.name)}</Button>],
        ['retention', t('Retention', '保持期間'), item => item.messageRetentionDuration ?? '—'],
        ['delete', t('Action', '操作'), item => remove(item.name, t('Its subscriptions keep their messages.', 'サブスクリプションとそのメッセージは残ります。'))]]}/>
    <Resources title={t('Subscriptions', 'サブスクリプション')} items={data?.subscriptions} loading={loading} empty={t('No subscriptions.', 'サブスクリプションはありません。')}
      actions={<Button disabled={loading || !data?.topics.length} onClick={() => show('createSubscription')}>{t('Create subscription', 'サブスクリプションを作成')}</Button>} columns={[
        ['id', t('Subscription ID', 'サブスクリプション ID'), item => <Button variant="inline-link" onClick={() => open('subscription', item.name)}>{idOf(item.name)}</Button>],
        ['topic', t('Topic', 'トピック'), item => idOf(item.topic)], ['deadline', t('Acknowledgement deadline', '確認応答期限'), item => item.ackDeadlineSeconds + ' s'],
        ['delete', t('Action', '操作'), item => remove(item.name, t('Its messages are deleted as well.', 'メッセージも削除されます。'))]]}/>
  </SpaceBetween>;
}

function CloudTasks({kit}) {
  const {t, api, open, loading, loaders, shown, show, back, refresh, remove} = kit;
  loaders.list = async signal => ({queues: await api.list(api.parent + '/queues', 'queues', signal)});
  loaders.queue = async (signal, name) => ({queue: await api.call('GET', name, signal), tasks: await api.list(name + '/tasks', 'tasks', signal)});
  const {data} = shown;
  if (shown.page === 'create') return <ResourceForm kit={kit} title={t('Create queue', 'キューを作成')} submit={t('Create', '作成')} fields={[
    {key: 'id', label: t('Queue name', 'キュー名'), description: t('Letters, digits and hyphens.', '英字、数字、ハイフンを使用できます。')},
    {key: 'rate', label: t('Maximum rate per second', '1 秒あたりの最大ディスパッチ数'), value: '500'}, {key: 'attempts', label: t('Maximum attempts', '最大試行回数'), value: '100'}]}
    create={({id, rate, attempts}) => open('list', undefined, signal => api.call('POST', api.parent + '/queues', signal,
      {name: api.parent + '/queues/' + id, rateLimits: {maxDispatchesPerSecond: rate}, retryConfig: {maxAttempts: attempts}}))}/>;
  if (shown.page === 'createTask') return <ResourceForm kit={kit} title={t('Create task for App Engine', 'App Engine へのタスクを作成')} submit={t('Create', '作成')} fields={[
    {key: 'uri', label: t('Relative URI', '相対 URI'), value: '/'}, {key: 'service', label: t('Service', 'サービス'), description: t('Without it, the default service.', '省略すると default サービスに送ります。')}, {key: 'body', label: t('Body', '本文')}]}
    create={({uri, service, body}) => open('queue', shown.name, signal => api.call('POST', shown.name + '/tasks', signal,
      {task: {appEngineHttpRequest: {relativeUri: uri, body: encode(body), ...(service && {appEngineRouting: {service}})}}}))}/>;
  if (shown.page === 'queue') {
    const {queue, tasks} = data, act = verb => () => open('queue', shown.name, signal => api.call('POST', shown.name + ':' + verb, signal, {}));
    const paused = queue.state === 'PAUSED';
    return <SpaceBetween size="l">
      <SpaceBetween direction="horizontal" size="s">{back}
        <Button disabled={loading} onClick={act(paused ? 'resume' : 'pause')}>{paused ? t('Resume queue', 'キューを再開') : t('Pause queue', 'キューを一時停止')}</Button>
        <Button disabled={loading || !tasks.length} onClick={act('purge')}>{t('Purge queue', 'キューをパージ')}</Button></SpaceBetween>
      <Container><KeyValuePairs columns={3} items={[{label: t('State', '状態'), value: queue.state}, {label: t('Maximum rate', '最大レート'), value: queue.rateLimits.maxDispatchesPerSecond + '/s'},
        {label: t('Maximum attempts', '最大試行回数'), value: queue.retryConfig.maxAttempts}, {label: t('Minimum backoff', '最小バックオフ'), value: queue.retryConfig.minBackoff}, {label: t('Maximum backoff', '最大バックオフ'), value: queue.retryConfig.maxBackoff}]}/></Container>
      <Resources title={t('Tasks', 'タスク')} items={tasks} loading={loading} empty={t('No tasks. A task that succeeded is gone.', 'タスクはありません。成功したタスクは消えます。')}
        actions={<SpaceBetween direction="horizontal" size="xs">{refresh('queue', shown.name)}<Button variant="primary" disabled={loading} onClick={() => show('createTask')}>{t('Create task', 'タスクを作成')}</Button></SpaceBetween>} columns={[
          ['id', t('Task ID', 'タスク ID'), item => idOf(item.name)], ['uri', 'URI', item => item.appEngineHttpRequest.relativeUri], ['time', t('Schedule time', 'スケジュール時刻'), item => item.scheduleTime],
          ['attempts', t('Attempts', '試行回数'), item => item.dispatchCount ?? 0], ['last', t('Last response', '最後のレスポンス'), item => item.lastAttempt?.responseStatus?.message ?? '—'],
          ['run', t('Action', '操作'), item => <Button variant="inline-link" disabled={loading} ariaLabel={t('Force run', '強制実行') + ' ' + idOf(item.name)} onClick={() => open('queue', shown.name, signal => api.call('POST', item.name + ':run', signal, {}))}>{t('Force run', '強制実行')}</Button>]]}/>
    </SpaceBetween>;
  }
  return <Resources title={t('Queues', 'キュー')} items={data?.queues} loading={loading} empty={t('No queues in this region.', 'このリージョンにキューはありません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">{refresh('list')}<Button variant="primary" disabled={loading || !data} onClick={() => show('create')}>{t('Create queue', 'キューを作成')}</Button></SpaceBetween>} columns={[
      ['id', t('Queue name', 'キュー名'), item => <Button variant="inline-link" onClick={() => open('queue', item.name)}>{idOf(item.name)}</Button>], ['state', t('State', '状態'), item => item.state],
      ['rate', t('Maximum rate', '最大レート'), item => item.rateLimits.maxDispatchesPerSecond + '/s'],
      ['delete', t('Action', '操作'), item => remove(item.name, t('Its tasks are deleted as well.', 'タスクも削除されます。'))]]}/>;
}

function CloudScheduler({kit}) {
  const {t, api, open, loading, loaders, shown, show, refresh, remove} = kit;
  loaders.list = async signal => ({jobs: await api.list(api.parent + '/jobs', 'jobs', signal)});
  const {data} = shown;
  const project = api.parent.split('/').slice(0, 2).join('/');
  if (shown.page === 'create') return <ResourceForm kit={kit} title={t('Create job', 'ジョブを作成')} submit={t('Create', '作成')} fields={[
    {key: 'id', label: t('Name', '名前'), description: t('Letters, digits, hyphens and underscores.', '英字、数字、ハイフン、アンダースコアを使用できます。')},
    {key: 'schedule', label: t('Frequency', '頻度'), value: '*/5 * * * *', description: t('unix-cron: minute, hour, day, month, weekday', 'unix-cron 形式（分 時 日 月 曜日）')}, {key: 'zone', label: t('Time zone', 'タイムゾーン'), value: 'UTC'},
    {key: 'target', label: t('Target type', 'ターゲット タイプ'), value: 'pubsub', options: [{value: 'pubsub', label: 'Pub/Sub'}, {value: 'appengine', label: 'App Engine HTTP'}]},
    {key: 'topic', label: t('Topic ID', 'トピック ID'), when: values => values.target === 'pubsub'}, {key: 'uri', label: t('Relative URI', '相対 URI'), value: '/', when: values => values.target === 'appengine'},
    {key: 'body', label: t('Message body', 'メッセージ本文')}]}
    create={({id, schedule, zone, target, topic, uri, body}) => open('list', undefined, signal => api.call('POST', api.parent + '/jobs', signal, {name: api.parent + '/jobs/' + id, schedule, timeZone: zone,
      ...(target === 'pubsub' ? {pubsubTarget: {topicName: project + '/topics/' + topic, data: encode(body)}} : {appEngineHttpTarget: {relativeUri: uri, body: encode(body)}})}))}/>;
  const act = (item, verb, label) => <Button variant="inline-link" disabled={loading} ariaLabel={label + ' ' + idOf(item.name)} onClick={() => open('list', undefined, signal => api.call('POST', item.name + ':' + verb, signal, {}))}>{label}</Button>;
  const result = item => !item.status ? t('Has not run yet', '未実行') : item.status.code ? item.status.message : t('Success', '成功');
  return <Resources title={t('Jobs', 'ジョブ')} items={data?.jobs} loading={loading} empty={t('No jobs in this region.', 'このリージョンにジョブはありません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">{refresh('list')}<Button variant="primary" disabled={loading || !data} onClick={() => show('create')}>{t('Create job', 'ジョブを作成')}</Button></SpaceBetween>} columns={[
      ['id', t('Name', '名前'), item => idOf(item.name)], ['state', t('State', '状態'), item => item.state], ['schedule', t('Frequency', '頻度'), item => item.schedule + ' (' + item.timeZone + ')'], ['target', t('Target', 'ターゲット'), targetOf],
      ['last', t('Last run', '前回の実行'), item => item.lastAttemptTime ?? '—'], ['status', t('Status of last execution', '前回の実行のステータス'), result], ['next', t('Next run', '次回の実行'), item => item.scheduleTime ?? '—'],
      ['act', t('Action', '操作'), item => <SpaceBetween direction="horizontal" size="s">{act(item, 'run', t('Force run', '強制実行'))}
        {item.state === 'PAUSED' ? act(item, 'resume', t('Resume', '再開')) : act(item, 'pause', t('Pause', '一時停止'))}{remove(item.name, t('The job does not run any more.', 'ジョブは実行されなくなります。'))}</SpaceBetween>]]}/>;
}
