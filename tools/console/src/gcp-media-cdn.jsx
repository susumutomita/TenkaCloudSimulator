import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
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
import {cacheModes, mediaCDN, routesOf, shortName} from './gcp-media-cdn.mjs';

const nothing = {services: [], origins: [], keysets: []};
const noService = {name: '', host: '', origin: '', mode: cacheModes[0]}, noOrigin = {name: '', address: 'gs://'}, noKeyset = {name: '', key: ''}, noRequest = {host: '', path: '/'};

export default function GCPMediaCDNView({request, invoke, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => mediaCDN(request, invoke, capability), [request, invoke, capability]);
  const [found, setFound] = useState(nothing), [service, setService] = useState(null), [answer, setAnswer] = useState(null), [notice, setNotice] = useState('');
  const [newService, setNewService] = useState(noService), [newOrigin, setNewOrigin] = useState(noOrigin), [newKeyset, setNewKeyset] = useState(noKeyset), [asked, setAsked] = useState(noRequest);
  const [removing, setRemoving] = useState(null), [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError(''); setNotice('');
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) show();
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  const list = (change, done) => perform(async signal => {
    await change?.(signal);
    const next = await api.list(signal);
    return () => { setFound(next); setService(null); setRemoving(null); done?.(); };
  });
  const open = target => perform(async signal => {
    const next = await api.get(target, signal);
    return () => { setService(next); setRemoving(null); setAnswer(null); setAsked({host: next.routing.hostRules[0].hosts[0].replaceAll('*', 'media'), path: '/'}); };
  });
  useEffect(() => { list(); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(() => list()), [shell, api]);

  const name = service && shortName(service.name);
  const text = (id, value, change, key, label) => <FormField label={label} controlId={'gcp-media-cdn-' + id + '-' + key}>
    <Input value={value[key]} disabled={loading} onChange={event => change(current => ({...current, [key]: event.detail.value}))}/></FormField>;
  const choice = (key, label, values) => <FormField label={label} controlId={'gcp-media-cdn-service-' + key}>
    <Select selectedOption={newService[key] ? {value: newService[key], label: newService[key]} : null} options={values.map(value => ({value, label: value}))} disabled={loading}
      placeholder={t('Choose', '選択')} onChange={event => { const value = event.detail.selectedOption.value; setNewService(current => ({...current, [key]: value})); }}/></FormField>;
  const adding = (submit, ready, label, fields) => <form onSubmit={event => { event.preventDefault(); submit(); }}>
    <SpaceBetween direction="horizontal" size="s" alignItems="end">{fields}<Button formAction="submit" disabled={loading || !ready}>{label}</Button></SpaceBetween></form>;
  const refresh = <Button iconName="refresh" disabled={loading} onClick={() => service ? open(name) : list()}>{t('Refresh', '更新')}</Button>;
  const removal = (collection, label) => ({id: 'delete', header: t('Action', '操作'), cell: item => <Button variant="inline-link" disabled={loading}
    ariaLabel={label + ' ' + shortName(item.name)} onClick={() => setRemoving({collection, name: shortName(item.name)})}>{t('Delete', '削除')}</Button>});

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('A service has no edge location, IP address, certificate or DNS name. A local path of the simulator evaluates its routes and serves objects of the local Cloud Storage buckets.', 'サービスにはエッジロケーション、IP アドレス、証明書、DNS 名がありません。シミュレーターのローカルパスがルートを評価し、ローカルの Cloud Storage バケットのオブジェクトを返します。')}>
    {service ? name : 'Media CDN'}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {notice && <Alert type="success" dismissible onDismiss={() => setNotice('')}>{notice}</Alert>}
      {removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(null)} header={t('Delete ' + removing.name + '?', removing.name + ' を削除しますか？')}
        action={<Button disabled={loading} onClick={() => list(signal => api.remove(removing.collection, removing.name, signal))}>{t('Confirm deletion', '削除を確認')}</Button>}/>}
      {!service && <SpaceBetween size="l">
        <Table items={found.services} trackBy="name" loading={loading} loadingText={t('Loading services', 'サービスを読み込み中')} columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => open(shortName(item.name))}>{shortName(item.name)}</Button>},
          {id: 'hosts', header: t('Hosts', 'ホスト'), cell: item => item.routing.hostRules.flatMap(rule => rule.hosts).join(', ')},
          {id: 'routes', header: t('Route rules', 'ルートルール'), cell: item => routesOf(item).length},
          {id: 'updated', header: t('Updated', '更新日時'), minWidth: 230, cell: item => item.updateTime}, removal('edgeCacheServices', t('Delete service', 'サービスを削除'))]}
          header={<Header variant="h2" counter={'(' + found.services.length + ')'} actions={refresh} description={t('The form creates a service with one route for every path. Use the API for more routes.', 'フォームは、すべてのパスに一致するルートを 1 つ持つサービスを作成します。ほかのルートは API で設定します。')}>{t('Services', 'サービス')}</Header>}
          footer={adding(() => list(signal => api.createService(newService, signal), () => setNewService(noService)), newService.name && newService.host && newService.origin, t('Create service', 'サービスを作成'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {text('service', newService, setNewService, 'name', t('Service name', 'サービス名'))}{text('service', newService, setNewService, 'host', t('Host', 'ホスト'))}
            {choice('origin', t('Origin', 'オリジン'), found.origins.map(item => shortName(item.name)))}{choice('mode', t('Cache mode', 'キャッシュモード'), cacheModes)}</SpaceBetween>)}
          empty={<Box textAlign="center">{t('No services.', 'サービスはありません。')}</Box>}/>
        <Table items={found.origins} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => shortName(item.name)}, {id: 'address', header: t('Address', 'アドレス'), cell: item => item.originAddress},
          {id: 'failover', header: t('Failover origin', 'フェイルオーバーオリジン'), cell: item => item.failoverOrigin ? shortName(item.failoverOrigin) : '—'}, removal('edgeCacheOrigins', t('Delete origin', 'オリジンを削除'))]}
          header={<Header variant="h2" counter={'(' + found.origins.length + ')'} description={t('The simulator reads only the buckets of the local project. It never contacts another origin, and a request for it gets 502.', 'シミュレーターが読み取るのはローカルプロジェクトのバケットだけです。ほかのオリジンには接続せず、リクエストは 502 になります。')}>{t('Origins', 'オリジン')}</Header>}
          footer={adding(() => list(signal => api.createOrigin(newOrigin, signal), () => setNewOrigin(noOrigin)), newOrigin.name && newOrigin.address, t('Create origin', 'オリジンを作成'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {text('origin', newOrigin, setNewOrigin, 'name', t('Origin name', 'オリジン名'))}{text('origin', newOrigin, setNewOrigin, 'address', t('Origin address', 'オリジンアドレス'))}</SpaceBetween>)}
          empty={<Box textAlign="center">{t('No origins.', 'オリジンはありません。')}</Box>}/>
        <Table items={found.keysets} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => shortName(item.name)}, {id: 'keys', header: t('Public keys', '公開鍵'), cell: item => item.publicKeys.map(key => key.id).join(', ')},
          removal('edgeCacheKeysets', t('Delete keyset', 'キーセットを削除'))]}
          header={<Header variant="h2" counter={'(' + found.keysets.length + ')'} description={t('Enter the Ed25519 public key in URL-safe base64. Never enter the private key.', 'Ed25519 の公開鍵を URL セーフな base64 で入力します。秘密鍵は入力しないでください。')}>{t('Keysets', 'キーセット')}</Header>}
          footer={adding(() => list(signal => api.createKeyset(newKeyset, signal), () => setNewKeyset(noKeyset)), newKeyset.name && newKeyset.key, t('Create keyset', 'キーセットを作成'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {text('keyset', newKeyset, setNewKeyset, 'name', t('Keyset name', 'キーセット名'))}{text('keyset', newKeyset, setNewKeyset, 'key', t('Public key', '公開鍵'))}</SpaceBetween>)}
          empty={<Box textAlign="center">{t('No keysets.', 'キーセットはありません。')}</Box>}/>
      </SpaceBetween>}
      {service && <SpaceBetween size="l">
        <SpaceBetween direction="horizontal" size="s"><Button disabled={loading} onClick={() => list()}>{t('Back to Media CDN', 'Media CDN に戻る')}</Button>{refresh}
          <Button disabled={loading} onClick={() => setRemoving({collection: 'edgeCacheServices', name})}>{t('Delete service', 'サービスを削除')}</Button></SpaceBetween>
        <Table items={routesOf(service)} trackBy="id" wrapLines columnDefinitions={[
          {id: 'priority', header: t('Priority', '優先度'), cell: item => item.priority}, {id: 'hosts', header: t('Hosts', 'ホスト'), minWidth: 180, cell: item => item.hosts || '—'},
          {id: 'match', header: t('Match', '一致条件'), minWidth: 180, cell: item => item.match}, {id: 'target', header: t('Origin or redirect', 'オリジンまたはリダイレクト'), cell: item => item.target},
          {id: 'mode', header: t('Cache mode', 'キャッシュモード'), cell: item => item.mode}, {id: 'keyset', header: t('Signed with', '署名キーセット'), cell: item => item.keyset}]}
          header={<Header variant="h2" description={t('The first route that matches answers. An answer of a local bucket is private, so only FORCE_CACHE_ALL caches it.', '最初に一致したルートが応答します。ローカルバケットの応答は private なので、FORCE_CACHE_ALL だけがキャッシュします。')}>{t('Route rules', 'ルートルール')}</Header>}/>
        <Container header={<Header variant="h2" description={t('Sends GET to the local path of the service. It is not a request from the internet.', 'サービスのローカルパスに GET を送信します。インターネットからのリクエストではありません。')}>{t('Try a request', 'リクエストを試す')}</Header>}>
          <SpaceBetween size="m">
            {adding(() => perform(async signal => { const next = await api.send(name, asked, signal); return () => setAnswer(next); }), asked.host && asked.path, t('Send', '送信'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
              {text('request', asked, setAsked, 'host', t('Host', 'ホスト'))}{text('request', asked, setAsked, 'path', t('Path and query', 'パスとクエリ'))}
              <Button disabled={loading || !asked.host || !asked.path} onClick={() => perform(async signal => { await api.invalidate(name, {host: asked.host, path: asked.path.split('?')[0]}, signal); return () => setNotice(t('The matching answers left the cache.', '一致する応答をキャッシュから削除しました。')); })}>{t('Invalidate cache', 'キャッシュを無効化')}</Button></SpaceBetween>)}
            {answer && <KeyValuePairs columns={4} items={[
              {label: t('Status', 'ステータス'), value: answer.status}, {label: t('Cache', 'キャッシュ'), value: answer.cache}, {label: t('Route', 'ルート'), value: answer.route}, {label: t('Origin', 'オリジン'), value: answer.origin},
              {label: 'Cache-Control', value: answer.control}, {label: 'Content-Type', value: answer.type}, {label: t('Bytes', 'バイト数'), value: answer.size}, {label: t('Answered address', '応答したアドレス'), value: answer.address},
              {label: t('Reason', '理由'), value: answer.reason}]}/>}
          </SpaceBetween></Container>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
