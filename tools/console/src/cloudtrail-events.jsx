import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {CLOUDTRAIL_LOOKUP_KEYS, cloudTrailEventHistory, cloudTrailEventsClient, cloudTrailLoggingState, cloudTrailRecordText} from './cloudtrail-events.mjs';

function useController(create, deps) {
  const [, redraw] = useState(0);
  const controller = useMemo(() => create(() => redraw(n => n + 1)), deps);
  return controller;
}

export function CloudTrailEventHistory({request, region}) {
  const {t} = useLocale();
  const history = useController(onChange => cloudTrailEventHistory(cloudTrailEventsClient({request, region}), onChange), [request, region]);
  const [key, setKey] = useState('');
  const [value, setValue] = useState('');
  const [opened, setOpened] = useState('');
  const record = useRef(null), opener = useRef(null);
  useEffect(() => { history.search({key:'', value:''}); return history.cancel; }, [history]);
  const view = history.state();
  const shown = view.events?.find(event => event.id === opened);
  // The record is below the table, so opening it moves the reader there, also
  // when the event is already open.
  useEffect(() => { if (opened) record.current?.focus(); }, [opened]);
  const open = id => {
    opener.current = document.activeElement;
    if (id === opened) record.current?.focus();
    else setOpened(id);
  };
  const close = () => { setOpened(''); opener.current?.focus(); };
  // A new lookup or page has other rows, so the record of an old one is not kept.
  const load = read => { setOpened(''); read(); };
  const none = {value:'', label:t('No attribute', '属性なし')};
  const options = [none, ...CLOUDTRAIL_LOOKUP_KEYS.map(name => ({value:name, label:name}))];
  return <Container header={<Header variant="h2" description={t(
    'Management events of this Region during the last 90 days: requests to the catalog services, and changes of Lambda code, IAM access key status, S3 public access settings and Systems Manager parameters. The simulator does not record the request and response bodies of the calls it serves.',
    'このリージョンの過去 90 日間の管理イベントです。カタログサービスへのリクエストと、Lambda のコード、IAM アクセスキーの状態、S3 のパブリックアクセス設定、Systems Manager のパラメータの変更を記録します。シミュレーターが受けた呼び出しのリクエストとレスポンスの本文は記録しません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={view.busy || view.page === 0} onClick={() => load(() => history.previous())}>{t('Previous page', '前のページ')}</Button>
      <Button disabled={view.busy || !history.hasNext()} onClick={() => load(() => history.next())}>{t('Next page', '次のページ')}</Button>
    </SpaceBetween>}>{t('Event history', 'イベント履歴')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s" alignItems="end">
        <FormField label={t('Lookup attribute', '検索属性')}><Select selectedOption={options.find(option => option.value === key)} options={options}
          onChange={({detail}) => { setKey(detail.selectedOption.value); if (!detail.selectedOption.value) setValue(''); }}/></FormField>
        <FormField label={t('Attribute value', '属性値')}><Input value={value} disabled={!key} onChange={({detail}) => setValue(detail.value)}/></FormField>
        <Button variant="primary" disabled={view.busy || (!!key && !value)} onClick={() => load(() => history.search({key, value}))}>{t('Look up events', 'イベントを検索')}</Button>
      </SpaceBetween>
      {!!view.error && <Alert type="error" header={t('Could not look up events', 'イベントを検索できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Looking up events…', 'イベントを検索中…')}</Box>}
      {view.events && <Table ariaLabels={{tableLabel:t('Event history', 'イベント履歴')}} trackBy="id" items={view.events} wrapLines columnDefinitions={[
        {id:'time', header:t('Event time (UTC)', 'イベント時刻 (UTC)'), minWidth:210, cell:row => <time dateTime={row.time}>{row.time}</time>},
        {id:'name', header:t('Event name', 'イベント名'), minWidth:180, cell:row => <Button variant="inline-link" ariaLabel={t('Open the record of', '記録を開く:') + ' ' + row.name + ' ' + row.time} onClick={() => open(row.id)}>{row.name}</Button>},
        {id:'source', header:t('Event source', 'イベントソース'), minWidth:220, cell:row => row.source},
        {id:'user', header:t('User name', 'ユーザー名'), minWidth:160, cell:row => row.user},
        {id:'resourceType', header:t('Resource type', 'リソースタイプ'), minWidth:200, cell:row => row.resources.length ? row.resources.map(item => <div key={item.type + item.name}>{item.type}</div>) : '-'},
        {id:'resourceName', header:t('Resource name', 'リソース名'), minWidth:200, cell:row => row.resources.length ? row.resources.map(item => <div key={item.type + item.name}>{item.name}</div>) : '-'},
        {id:'readOnly', header:t('Read-only', '読み取り専用'), minWidth:120, cell:row => row.readOnly ? t('Yes', 'はい') : t('No', 'いいえ')},
        {id:'error', header:t('Error code', 'エラーコード'), minWidth:200, cell:row => row.errorCode || '-'},
        {id:'id', header:t('Event ID', 'イベント ID'), minWidth:320, cell:row => <code className="resource-identifier">{row.id}</code>},
      ]} header={<Header variant="h3" counter={'(' + view.events.length + ')'}>{t('Page', 'ページ') + ' ' + (view.page + 1)}</Header>}
        empty={<Box textAlign="center">{t('No events match this lookup', 'この条件に一致するイベントはありません')}</Box>}/>}
      {shown && <Container header={<Header variant="h3" description={shown.id}
        actions={<Button onClick={close}>{t('Close', '閉じる')}</Button>}>{t('Event record', 'イベントレコード') + ': ' + shown.name}</Header>}>
        <pre ref={record} className="catalog-json" tabIndex={0} aria-label={t('Event record', 'イベントレコード')}>{cloudTrailRecordText(shown)}</pre>
      </Container>}
    </SpaceBetween>
  </Container>;
}

export function CloudTrailLogging({request, region, arn}) {
  const {t} = useLocale();
  const logging = useController(onChange => cloudTrailLoggingState(cloudTrailEventsClient({request, region}), onChange), [request, region]);
  useEffect(() => { logging.select(arn); return logging.clear; }, [logging, arn]);
  const view = logging.state();
  const status = view.arn === arn ? view.status : null;
  const never = t('Never', 'なし');
  return <Container header={<Header variant="h2" description={t(
    'Saved logging state only. No log file is delivered, and the event history does not depend on it.',
    '保存されたログ記録の状態のみです。ログファイルは配信されず、イベント履歴はこの状態に依存しません。')}
    actions={status && <Button disabled={view.busy} onClick={() => logging.setLogging(!status.logging)}>
      {status.logging ? t('Stop logging', 'ログ記録を停止') : t('Start logging', 'ログ記録を開始')}</Button>}>{t('Logging state', 'ログ記録の状態')}</Header>}>
    <SpaceBetween size="m">
      {!!view.error && <Alert type="error" header={t('Could not read or change the logging state', 'ログ記録の状態を取得または変更できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Working…', '処理中…')}</Box>}
      {status && <KeyValuePairs columns={3} items={[
        {label:t('Logging', 'ログ記録'), value:status.logging ? t('On', 'オン') : t('Off', 'オフ')},
        {label:t('Last started (UTC)', '最終開始時刻 (UTC)'), value:status.started || never},
        {label:t('Last stopped (UTC)', '最終停止時刻 (UTC)'), value:status.stopped || never},
      ]}/>}
    </SpaceBetween>
  </Container>;
}
