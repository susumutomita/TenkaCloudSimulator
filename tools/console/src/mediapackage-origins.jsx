import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {acceptFor, call, configurationBody, emptyPages, endpointBody, packageType, pagePath, switchFilter} from './mediapackage-origins.mjs';

// The two native lists: live origin endpoints (filtered by channel) and VOD
// packaging configurations (filtered by packaging group).
const KINDS = {
  endpoints: {service: 'mediapackage', path: '/origin_endpoints', member: 'originEndpoints', filterKey: 'channelId', build: endpointBody},
  configurations: {service: 'mediapackage-vod', path: '/packaging_configurations', member: 'packagingConfigurations', filterKey: 'packagingGroupId', build: configurationBody},
};

const code = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// One list with its own request handling and error state. Changing the filter
// aborts the previous load and drops its result through the epoch.
export default function MediaPackageOrigins({kind, region, request}) {
  const {t} = useLocale();
  const spec = KINDS[kind];
  const [view, setView] = useState({filter: '', pages: emptyPages, epoch: 0});
  const viewRef = useRef(view);
  viewRef.current = view;
  const [filterInput, setFilterInput] = useState('');
  const [form, setForm] = useState({id: '', channel: '', group: '', segment: '', manifest: '', description: ''});
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const current = useRef(null);
  useEffect(() => () => current.current?.abort(), []);

  const run = useCallback(async (action, success, replace = false) => {
    if (current.current && !replace) return;
    current.current?.abort();
    const controller = new AbortController();
    current.current = controller; setBusy(true); setFeedback(null);
    try {
      await action(controller.signal);
      if (current.current === controller && success) setFeedback({type: 'success', message: success});
    } catch (error) {
      if (current.current === controller && error.name !== 'AbortError') setFeedback({type: 'error', message: error.message});
    } finally {
      if (current.current === controller) { current.current = null; setBusy(false); }
    }
  }, []);

  const load = useCallback(async (target, index, signal) => {
    const body = await call(request, spec.service, region, 'GET', pagePath(spec.path, {[spec.filterKey]: target.filter}, target.pages, index), undefined, signal);
    setView(v => acceptFor(v, target.epoch, index, body[spec.member] || [], body.nextToken));
  }, [request, region, spec]);

  const filterBy = value => {
    const next = switchFilter(viewRef.current, value.trim());
    viewRef.current = next; setView(next);
    run(signal => load(next, 0, signal), null, true);
  };
  useEffect(() => { filterBy(''); }, [load]); // eslint-disable-line react-hooks/exhaustive-deps

  const create = () => {
    const parsed = spec.build(form);
    if (parsed.error) return setFeedback({type: 'error', message: t(parsed.error, parsed.error)});
    run(async signal => {
      await call(request, spec.service, region, 'POST', spec.path, parsed.body, signal);
      await load(viewRef.current, 0, signal);
    }, t('Created.', '作成しました。'));
  };
  const remove = id => run(async signal => {
    await call(request, spec.service, region, 'DELETE', spec.path + '/' + encodeURIComponent(id), undefined, signal);
    await load(viewRef.current, 0, signal);
  }, t('Deleted.', '削除しました。'));

  const field = key => ({value: form[key], disabled: busy, onChange: ({detail}) => setForm(f => ({...f, [key]: detail.value}))});
  const {pages} = view;
  const endpoints = kind === 'endpoints';
  return <Container header={<Header variant="h2" description={endpoints
    ? t('An HLS endpoint delivers the HLS that an encoder sends to its channel at its own Url. The other packages are stored settings only, and DRM encryption is refused.',
      'HLS のエンドポイントは、エンコーダーがチャネルに送った HLS を Url で配信します。ほかのパッケージは設定の保存だけで、DRM 暗号化は拒否されます。')
    : t('Packaging configurations are stored with their packaging settings. No asset is packaged, and DRM encryption is refused.',
      'パッケージング設定はパッケージ設定と共に保存されます。アセットはパッケージ化されず、DRM 暗号化は拒否されます。')}>
    {endpoints ? t('Origin endpoints', 'オリジンエンドポイント') : t('Packaging configurations', 'パッケージング設定')}</Header>}>
    <SpaceBetween size="s">
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      <FormField label={endpoints ? t('Channel ID filter', 'チャネル ID で絞り込み') : t('Packaging group ID filter', 'パッケージンググループ ID で絞り込み')}
        secondaryControl={<Button ariaLabel={t('List with this filter', 'この条件で一覧表示')} onClick={() => filterBy(filterInput)}>{t('List', '一覧表示')}</Button>}>
        <Input value={filterInput} onChange={({detail}) => setFilterInput(detail.value)}/></FormField>
      <Table variant="embedded" items={pages.items} trackBy="id" empty={t('Nothing on this page', 'このページには何もありません')}
        footer={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || pages.page === 0} onClick={() => run(signal => load(viewRef.current, pages.page - 1, signal))}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={busy || !pages.tokens[pages.page + 1]} onClick={() => run(signal => load(viewRef.current, pages.page + 1, signal))}>{t('Next page', '次のページ')}</Button>
        </SpaceBetween>}
        columnDefinitions={[
          {id: 'id', header: 'ID', minWidth: 160, cell: item => item.id},
          {id: 'parent', header: endpoints ? t('Channel', 'チャネル') : t('Packaging group', 'パッケージンググループ'), minWidth: 140, cell: item => endpoints ? item.channelId : item.packagingGroupId},
          {id: 'package', header: t('Package', 'パッケージ'), minWidth: 120, cell: item => packageType(item)},
          {id: 'arn', header: 'ARN', minWidth: 320, cell: item => code(item.arn)},
          {id: 'delete', header: '', minWidth: 90, cell: item => <Button variant="inline-link" disabled={busy} ariaLabel={t('Delete ', '削除 ') + item.id} onClick={() => remove(item.id)}>{t('Delete', '削除')}</Button>}]}/>
      <FormField label="ID"><Input {...field('id')}/></FormField>
      {endpoints ? <>
        <FormField label={t('Channel ID', 'チャネル ID')}><Input {...field('channel')}/></FormField>
        <FormField label={t('HLS segment duration (seconds, optional)', 'HLS セグメント長 (秒、任意)')}><Input {...field('segment')}/></FormField>
        <FormField label={t('Description (optional)', '説明 (任意)')}><Input {...field('description')}/></FormField>
        <Button disabled={busy} onClick={create}>{t('Create HLS origin endpoint', 'HLS オリジンエンドポイントを作成')}</Button>
      </> : <>
        <FormField label={t('Packaging group ID', 'パッケージンググループ ID')}><Input {...field('group')}/></FormField>
        <FormField label={t('HLS manifest name', 'HLS マニフェスト名')}><Input {...field('manifest')}/></FormField>
        <Button disabled={busy} onClick={create}>{t('Create HLS packaging configuration', 'HLS パッケージング設定を作成')}</Button>
      </>}
    </SpaceBetween>
  </Container>;
}
