import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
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
import {cloudSQL, isMySQL, tierOf, versions} from './gcp-cloudsql.mjs';

const noChild = {database: '', user: '', host: '%', password: ''};

export default function GCPCloudSQLView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => cloudSQL(request, capability), [request, capability]);
  const newInstance = {name: '', region: capability.regions[0], databaseVersion: 'POSTGRES_15', tier: tierOf('POSTGRES_15')};
  const [page, setPage] = useState('list'), [instances, setInstances] = useState([]), [detail, setDetail] = useState(null);
  const [form, setForm] = useState(newInstance), [child, setChild] = useState(noChild), [removing, setRemoving] = useState(false);
  const [loading, setLoading] = useState(false), [error, setError] = useState('');
  const pending = useRef(null);

  // One action runs at a time; a newer one replaces it, and its late result is dropped.
  async function perform(action) {
    pending.current?.abort();
    const handle = new AbortController(); pending.current = handle;
    setLoading(true); setError('');
    try {
      const show = await action(handle.signal);
      if (pending.current === handle) show();
    } catch (cause) {
      if (pending.current === handle) setError(cause.message);
    } finally { if (pending.current === handle) setLoading(false); }
  }
  const list = change => perform(async signal => {
    await change?.(signal);
    const found = await api.list(signal);
    return () => { setInstances(found); setPage('list'); setDetail(null); setRemoving(false); setChild(noChild); };
  });
  const open = (name, change) => perform(async signal => {
    await change?.(signal);
    const found = await api.get(name, signal);
    return () => { setDetail(found); setPage('detail'); setRemoving(false); setChild(noChild); };
  });
  useEffect(() => { list(); return () => { pending.current?.abort(); pending.current = null; }; }, [api]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(() => list()), [shell, api]);

  const instance = detail?.instance, name = instance?.name;
  const text = (value, change, key, label, extra = {}) => <FormField label={label} controlId={'gcp-cloudsql-' + key}>
    <Input value={value[key]} disabled={loading} onChange={event => change(current => ({...current, [key]: event.detail.value}))} {...extra}/></FormField>;
  const choice = (key, label, values, more = () => ({})) => <FormField label={label} controlId={'gcp-cloudsql-' + key}>
    <Select selectedOption={{value: form[key], label: form[key]}} options={values.map(value => ({value, label: value}))} disabled={loading}
      onChange={event => { const value = event.detail.selectedOption.value; setForm(current => ({...current, [key]: value, ...more(value)})); }}/></FormField>;
  const refresh = <Button iconName="refresh" disabled={loading} onClick={() => page === 'detail' ? open(name) : list()}>{t('Refresh', '更新')}</Button>;
  const back = <Button formAction="none" disabled={loading} onClick={() => list()}>{t('Back to instances', 'インスタンス一覧に戻る')}</Button>;
  const removal = (label, change) => ({id: 'delete', header: t('Action', '操作'), cell: item => <Button variant="inline-link" disabled={loading}
    ariaLabel={label + ' ' + item.name} onClick={() => open(name, signal => change(item, signal))}>{t('Delete', '削除')}</Button>});
  const adding = (submit, ready, label, fields) => <form onSubmit={event => { event.preventDefault(); open(name, submit); }}>
    <SpaceBetween direction="horizontal" size="s" alignItems="end">{fields}<Button formAction="submit" disabled={loading || !ready}>{label}</Button></SpaceBetween></form>;

  return <ContentLayout header={<Header variant="h1" actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}
    description={t('The simulator has no database server. Instances keep their configuration and stay PENDING_CREATE. Cloud SQL itself accepts databases, users, backups and changes only when the instance runs.', 'シミュレーターにはデータベースサーバーがありません。インスタンスは設定だけを保存し、PENDING_CREATE のままです。実際の Cloud SQL は、インスタンスが実行中のときだけデータベース、ユーザー、バックアップ、変更を受け付けます。')}>
    {page === 'list' ? t('Instances', 'インスタンス') : page === 'create' ? t('Create instance', 'インスタンスを作成') : name}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('The request failed', 'リクエストが失敗しました')}>{error}</Alert>}
      {page === 'list' && <Table items={instances} trackBy="name" loading={loading} loadingText={t('Loading instances', 'インスタンスを読み込み中')} columnDefinitions={[
        {id: 'name', header: t('Instance ID', 'インスタンス ID'), minWidth: 180, cell: item => <Button variant="inline-link" onClick={() => open(item.name)}>{item.name}</Button>},
        {id: 'state', header: t('State', '状態'), cell: item => item.state},
        {id: 'version', header: t('Version', 'バージョン'), cell: item => item.databaseVersion},
        {id: 'edition', header: t('Edition', 'エディション'), cell: item => item.settings.edition},
        {id: 'region', header: t('Region', 'リージョン'), cell: item => item.region}]}
        header={<Header variant="h2" counter={'(' + instances.length + ')'} actions={<SpaceBetween direction="horizontal" size="s">{refresh}
          <Button variant="primary" disabled={loading} onClick={() => { setForm(newInstance); setError(''); setPage('create'); }}>{t('Create instance', 'インスタンスを作成')}</Button></SpaceBetween>}>{t('Instances', 'インスタンス')}</Header>}
        empty={<Box textAlign="center">{t('No instances.', 'インスタンスはありません。')}</Box>}/>}
      {page === 'create' && <form onSubmit={event => { event.preventDefault(); open(form.name, signal => api.create(form, signal)); }}>
        <Form actions={<SpaceBetween direction="horizontal" size="s">{back}<Button variant="primary" formAction="submit" loading={loading} disabled={!form.name}>{t('Create', '作成')}</Button></SpaceBetween>}>
          <Container><SpaceBetween size="m">
            {text(form, setForm, 'name', t('Instance ID', 'インスタンス ID'))}
            {choice('databaseVersion', t('Database version', 'データベースのバージョン'), versions.map(([version]) => version), version => ({tier: tierOf(version)}))}
            {choice('region', t('Region', 'リージョン'), capability.regions)}
            {text(form, setForm, 'tier', t('Machine type', 'マシンタイプ'))}
          </SpaceBetween></Container>
        </Form>
      </form>}
      {page === 'detail' && <SpaceBetween size="l">
        <SpaceBetween direction="horizontal" size="s">{back}{refresh}
          <Button disabled={loading || instance.settings.deletionProtectionEnabled} onClick={() => setRemoving(true)}>{t('Delete instance', 'インスタンスを削除')}</Button></SpaceBetween>
        {removing && <Alert type="warning" dismissible onDismiss={() => setRemoving(false)} header={t('Delete this instance with its databases and users?', 'このインスタンスをデータベースとユーザーとともに削除しますか？')}
          action={<Button disabled={loading} onClick={() => list(signal => api.remove(name, signal))}>{t('Confirm deletion', '削除を確認')}</Button>}/>}
        <Container><KeyValuePairs columns={4} items={[
          {label: t('State', '状態'), value: instance.state}, {label: t('Connection name', '接続名'), value: instance.connectionName},
          {label: t('Version', 'バージョン'), value: instance.databaseVersion}, {label: t('Edition', 'エディション'), value: instance.settings.edition},
          {label: t('Machine type', 'マシンタイプ'), value: instance.settings.tier}, {label: t('Storage', 'ストレージ'), value: instance.settings.dataDiskSizeGb + ' GB ' + instance.settings.dataDiskType},
          {label: t('Availability', '可用性'), value: instance.settings.availabilityType}, {label: t('Created', '作成日時'), value: instance.createTime}]}/></Container>
        <Table items={detail.databases} trackBy="name" columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: item => item.name}, {id: 'charset', header: t('Character set', '文字セット'), cell: item => item.charset || '—'},
          {id: 'collation', header: t('Collation', '照合順序'), cell: item => item.collation || '—'}, removal(t('Delete database', 'データベースを削除'), (item, signal) => api.removeDatabase(name, item.name, signal))]}
          header={<Header variant="h2" description={t('Requested databases. They wait for a database server. Cloud SQL itself accepts them only when the instance runs.', '作成を要求したデータベースです。データベースサーバーを待っています。実際の Cloud SQL は、インスタンスが実行中のときだけ受け付けます。')}>{t('Databases', 'データベース')}</Header>}
          footer={adding(signal => api.createDatabase(name, child.database, signal), child.database, t('Create database', 'データベースを作成'), text(child, setChild, 'database', t('Database name', 'データベース名')))}
          empty={<Box textAlign="center">{t('No databases.', 'データベースはありません。')}</Box>}/>
        <Table items={detail.users} trackBy={item => item.name + '@' + item.host} columnDefinitions={[
          {id: 'name', header: t('User name', 'ユーザー名'), minWidth: 180, cell: item => item.name}, {id: 'host', header: t('Host', 'ホスト'), cell: item => item.host || '—'},
          {id: 'type', header: t('Type', '種類'), cell: item => item.type}, removal(t('Delete user', 'ユーザーを削除'), (item, signal) => api.removeUser(name, item, signal))]}
          header={<Header variant="h2" description={t('Requested users. The simulator does not keep their passwords. Cloud SQL itself accepts users only when the instance runs.', '作成を要求したユーザーです。シミュレーターはパスワードを保存しません。実際の Cloud SQL は、インスタンスが実行中のときだけ受け付けます。')}>{t('Users', 'ユーザー')}</Header>}
          footer={adding(signal => api.createUser(name, {name: child.user, ...(isMySQL(instance) && {host: child.host}), ...(child.password && {password: child.password})}, signal), child.user, t('Create user', 'ユーザーを作成'), <SpaceBetween direction="horizontal" size="s" alignItems="end">
            {text(child, setChild, 'user', t('User name', 'ユーザー名'))}{isMySQL(instance) && text(child, setChild, 'host', t('Host', 'ホスト'))}
            {text(child, setChild, 'password', t('Password', 'パスワード'), {type: 'password', autoComplete: 'new-password'})}</SpaceBetween>)}
          empty={<Box textAlign="center">{t('No users.', 'ユーザーはありません。')}</Box>}/>
        <Table items={detail.operations} trackBy="name" wrapLines columnDefinitions={[
          {id: 'type', header: t('Type', '種類'), cell: item => item.operationType}, {id: 'status', header: t('Status', 'ステータス'), cell: item => item.status},
          {id: 'started', header: t('Requested', '要求日時'), minWidth: 230, cell: item => item.insertTime}, {id: 'ended', header: t('Ended', '終了日時'), minWidth: 230, cell: item => item.endTime || '—'},
          {id: 'message', header: t('Message', 'メッセージ'), cell: item => item.error?.errors[0].message || item.apiWarning?.message || '—'}]}
          header={<Header variant="h2" description={t('The newest 50 operations.', '最新の 50 件です。')}>{t('Operations', 'オペレーション')}</Header>}/>
      </SpaceBetween>}
    </SpaceBetween>
  </ContentLayout>;
}
