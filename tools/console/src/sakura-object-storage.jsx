import React, {useCallback, useContext, useLayoutEffect, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {SakuraNavigation} from './sakura-console.jsx';
import {objectStorageClient} from './sakura-object-storage.mjs';
import './sakura-object-storage.css';

function Overview({data, open, createAccount, usage}) {
  const {t, locale} = useLocale();
  const {account, buckets, permissions, quota} = data;
  if (!account) return <>
    <p>{t('Create a site account to manage buckets and permissions here.', 'このサイトでバケットとパーミッションを管理するには、サイトアカウントを作成してください。')}</p>
    <button className="sakura-primary" onClick={createAccount}>{t('Create site account', 'サイトアカウントを作成')}</button>
  </>;
  return <>
    <div className="sakura-toolbar">
      <h2>{t('Site account', 'サイトアカウント')}</h2>
      <button disabled={buckets.length > 0} onClick={() => open('deleteAccount')}>{t('Delete site account', 'サイトアカウントを削除')}</button>
    </div>
    <dl className="sakura-properties">
      <dt>{t('Account ID', 'アカウント ID')}</dt><dd>{account.resource_id}</dd>
      <dt>{t('Created', '作成日時')}</dt><dd><time dateTime={account.created_at}>
        {new Date(account.created_at).toLocaleString(locale, {dateStyle: 'medium', timeStyle: 'short'})}
      </time></dd>
    </dl>
    {buckets.length > 0 && <p>{t('Delete all buckets before deleting the site account.', 'サイトアカウントを削除するには、先にすべてのバケットを削除してください。')}</p>}
    <div className="sakura-toolbar">
      <h2 id="storage-buckets">{t('Buckets', 'バケット')} ({buckets.length})</h2>
      <button className="sakura-primary" disabled={buckets.length >= quota.num_buckets}
        onClick={() => open('createBucket')}>{t('Create bucket', 'バケットを作成')}</button>
    </div>
    <p>{t(`Up to ${quota.num_buckets} buckets across all sites.`, `全サイト合計で最大 ${quota.num_buckets} 個まで作成できます。`)}</p>
    {buckets.length > 0 && <div className="sakura-table-wrap"><table aria-labelledby="storage-buckets">
      <thead><tr><th scope="col">{t('Bucket name', 'バケット名')}</th>
        <th scope="col">{t('Resource ID', 'リソース ID')}</th><th scope="col">{t('Actions', '操作')}</th></tr></thead>
      <tbody>{buckets.map(bucket => <tr key={bucket.resource_id}>
        <th scope="row">{bucket.name}</th><td>{bucket.resource_id}</td>
        <td><div className="storage-actions">
          <button onClick={() => usage(bucket.name)}>{t('View usage', '使用量を表示')}</button>
          <button onClick={() => open('deleteBucket', bucket)}>{t('Delete bucket', 'バケットを削除')}</button>
        </div></td>
      </tr>)}</tbody>
    </table></div>}
    <div className="sakura-toolbar">
      <h2 id="storage-permissions">{t('Permissions', 'パーミッション')} ({permissions.length} / {quota.num_permissions})</h2>
      <button className="sakura-primary" disabled={permissions.length >= quota.num_permissions}
        onClick={() => open('createPermission')}>{t('Create permission', 'パーミッションを作成')}</button>
    </div>
    {permissions.length > 0 && <div className="sakura-table-wrap"><table aria-labelledby="storage-permissions">
      <thead><tr><th scope="col">{t('Display name and ID', '表示名と ID')}</th>
        <th scope="col">{t('Bucket access', 'バケットごとの権限')}</th><th scope="col">{t('Actions', '操作')}</th></tr></thead>
      <tbody>{permissions.map(permission => <tr key={permission.id}>
        <th scope="row"><bdi>{permission.display_name}</bdi><div>ID {permission.id}</div></th>
        <td>{permission.bucket_controls.length ? permission.bucket_controls.map(({bucket_name, can_read, can_write}) =>
          <div key={bucket_name}><strong>{bucket_name}</strong> {[
            can_read && t('Read', '読み取り'), can_write && t('Write', '書き込み'),
          ].filter(Boolean).join(' / ') || t('No access', '権限なし')}</div>) : t('No buckets', 'バケットなし')}</td>
        <td><div className="storage-actions">
          <button onClick={() => open('editPermission', permission)}>{t('Edit permission', 'パーミッションを編集')}</button>
          <button onClick={() => open('deletePermission', permission)}>{t('Delete permission', 'パーミッションを削除')}</button>
        </div></td>
      </tr>)}</tbody>
    </table></div>}
  </>;
}

function Usage({name, data}) {
  const {t, locale} = useLocale();
  const bytes = Math.round(data.amount_gib_per_bucket * 2 ** 30);
  const size = bytes.toLocaleString(locale);
  return <>
    <dl className="sakura-properties">
      <dt>{t('Bucket name', 'バケット名')}</dt><dd>{name}</dd>
      <dt>{t('Objects', 'オブジェクト数')}</dt><dd>{data.num_objects_per_bucket}</dd>
      <dt>{t('Storage used', '使用量')}</dt><dd>
        {t(`${size} ${bytes === 1 ? 'byte' : 'bytes'}`, `${size} バイト`)}
      </dd>
    </dl>
    <p>{t('The count includes versions and delete markers. Storage includes versions and uploaded parts.', 'オブジェクト数にはバージョンと削除マーカーを含みます。使用量にはバージョンとアップロード済みのパートを含みます。')}</p>
  </>;
}

function FormActions({cancel, editing}) {
  const {t} = useLocale();
  return <div className="sakura-actions">
    <button type="button" onClick={cancel}>{t('Cancel', 'キャンセル')}</button>
    <button className="sakura-primary" type="submit">{editing ? t('Save changes', '変更を保存') : t('Create', '作成')}</button>
  </div>;
}

function BucketForm({save, cancel}) {
  const {t} = useLocale();
  const [name, setName] = useState('');
  const [invalid, setInvalid] = useState(false);
  return <form className="sakura-form" onSubmit={event => {
    event.preventDefault();
    if (!/^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/.test(name)) return setInvalid(true);
    save(name);
  }}>
    <label>{t('Bucket name', 'バケット名')}<input autoFocus autoComplete="off" required value={name}
      aria-describedby="storage-bucket-rule" aria-invalid={invalid} onChange={event => {
        setName(event.target.value);
        setInvalid(false);
      }}/></label>
    <p id="storage-bucket-rule" className={invalid ? 'sakura-error' : undefined} role={invalid ? 'alert' : undefined}>
      {t('Use 3–63 lowercase letters, digits or hyphens. Start and end with a letter or digit.', '半角英小文字、数字、ハイフンで 3〜63 文字にしてください。先頭と末尾にハイフンは使えません。')}
    </p>
    <p>{t('Names must be unique across sites. A deleted name cannot be reused until next month in Japan.', '全サイトで一意の名前が必要です。削除した名前は日本時間の翌月まで再利用できません。')}</p>
    <FormActions cancel={cancel}/>
  </form>;
}

function PermissionForm({buckets, permission, save, cancel}) {
  const {t} = useLocale();
  const [name, setName] = useState(permission?.display_name ?? '');
  const [invalid, setInvalid] = useState(false);
  // An explicit false/false control and an absent bucket are different API values.
  const [controls, setControls] = useState(() => new Map(permission?.bucket_controls.map(
    ({bucket_name, can_read, can_write}) => [bucket_name, {can_read, can_write}])));
  function toggle(bucket, field, checked) {
    const next = new Map(controls);
    const rights = next.get(bucket) ?? {can_read: false, can_write: false};
    if (field === 'include' && !checked) next.delete(bucket);
    else next.set(bucket, field === 'include' ? rights : {...rights, [field]: checked});
    setControls(next);
  }
  function submit(event) {
    event.preventDefault();
    if (Array.from(name).length > 255) return setInvalid(true);
    save({display_name: name, bucket_controls: Array.from(controls, ([bucket_name, rights]) => ({bucket_name, ...rights}))});
  }
  return <form className="sakura-form" onSubmit={submit}>
    {permission && <p>{t('Permission ID', 'パーミッション ID')} {permission.id}</p>}
    <label>{t('Display name', '表示名')}<input autoFocus autoComplete="off" required aria-invalid={invalid}
      value={name} onChange={event => { setName(event.target.value); setInvalid(false); }}/></label>
    {invalid && <p className="sakura-error" role="alert">{t('Use at most 255 characters.', '255 文字以内で入力してください。')}</p>}
    <fieldset>
      <legend>{t('Bucket access', 'バケットごとの権限')}</legend>
      {buckets.length === 0 ? <p>{t('You can add buckets later.', 'バケットは後から追加できます。')}</p> :
        <p>{t('Read or Write selects a bucket. Write also allows deletion. Clear Include to remove the entry.', '読み取りや書き込みを選ぶと、バケットが対象になります。書き込みには削除も含みます。「対象」を外すと設定を削除します。')}</p>}
      {buckets.map(({name}) => <div role="group" aria-label={name} className="storage-grants" key={name}>
        <strong>{name}</strong>
        {[['include', t('Include', '対象')], ['can_read', t('Read', '読み取り')], ['can_write', t('Write', '書き込み')]].map(([field, label]) =>
          <label key={field}><input type="checkbox" aria-label={`${label} ${name}`}
            checked={field === 'include' ? controls.has(name) : !!controls.get(name)?.[field]}
            onChange={event => toggle(name, field, event.target.checked)}/>{label}</label>)}
      </div>)}
    </fieldset>
    <FormActions editing={!!permission} cancel={cancel}/>
  </form>;
}

function ConfirmDelete({target, label, children, remove, cancel}) {
  const {t} = useLocale();
  const [entered, setEntered] = useState('');
  return <form className="sakura-form" onSubmit={event => {
    event.preventDefault();
    if (entered === target) remove();
  }}>
    <div id="storage-warning">{children}<strong><bdi>{target}</bdi></strong></div>
    <label>{label}<input autoFocus required autoComplete="off" aria-describedby="storage-warning"
      value={entered} onChange={event => setEntered(event.target.value)}/></label>
    <div className="sakura-actions">
      <button type="button" onClick={cancel}>{t('Cancel', 'キャンセル')}</button>
      <button type="submit" className="sakura-danger" disabled={entered !== target}>{t('Delete', '削除')}</button>
    </div>
  </form>;
}

function Failure({error}) {
  const {t} = useLocale();
  const {status, stale, writing, operation} = error;
  function message() {
    if (stale) return t('The selected resource changed. Your changes were not saved. Refresh before trying again.', '対象が変更されたため、保存を中止しました。更新してからやり直してください。');
    if (status === 403) return t('Only the configured owner can manage Object Storage.', '設定された所有者だけがオブジェクトストレージを管理できます。');
    if (status === 404) return t('Resource not found. Refresh the overview.', 'リソースが見つかりません。一覧を更新してください。');
    if (status === 400) return t('The API rejected these settings. Check the values.', '設定が受け付けられませんでした。入力値を確認してください。');
    if (status === 409) {
      if (operation === 'createBucket') return t('Check the bucket limit and whether the name is in use or was deleted this month.', 'バケット数の上限、名前の重複、今月削除した名前の再利用を確認してください。');
      if (operation === 'deleteBucket') return t('Remove all objects, versions, delete markers and unfinished uploads first.', '先にオブジェクト、バージョン、削除マーカー、未完了のアップロードをすべて削除してください。');
      return t('Check the saved account, buckets and permission limit after refreshing.', '更新して、アカウント、バケット、パーミッションの上限を確認してください。');
    }
    return writing ? t('The change could not be confirmed. Refresh to check before trying again.', '変更結果を確認できません。再試行の前に更新して保存状況を確認してください。')
      : t('Could not read the data. Try Refresh.', '読み込めませんでした。「更新」で再試行してください。');
  }
  return <p className="sakura-error" role="alert">{status && <strong>HTTP {status} </strong>}{message()}</p>;
}

export default function SakuraObjectStorage({request}) {
  const {t} = useLocale();
  const shell = useContext(SakuraNavigation);
  const active = useRef(null);
  const heading = useRef(null);
  const [view, setView] = useState({pending: true});
  const {sites, site, data, bucket, panel, target, error, pending, writing, saved} = view;

  // A site switch may replace a read, even if the old transport ignores abort.
  // Refresh only issues reads, including after a lost acknowledgement.
  const load = useCallback(async ({sites, site, bucket, change, check, operation, focus = true} = {}) => {
    if (active.current?.writing) return;
    active.current?.controller.abort();
    const task = {controller: new AbortController(), writing: !!change};
    active.current = task;
    const client = objectStorageClient(request, task.controller.signal);
    setView({sites, site, bucket, pending: true, writing: !!change});
    if (focus) heading.current?.focus();
    let sent = false;
    try {
      if (!sites) {
        sites = await client.sites();
        if (active.current !== task) return;
        site = sites[0].id;
        setView({sites, site, pending: true});
      }
      if (check) {
        const latest = await client.overview(site);
        if (active.current !== task) return;
        if (!check(latest)) return setView({sites, site, error: {stale: true}});
      }
      if (change) {
        sent = true;
        await change(client);
        if (active.current !== task) return;
        task.writing = false;
        setView({sites, site, pending: true, saved: true});
      }
      const data = bucket ? await client.usage(site, bucket) : await client.overview(site);
      if (active.current === task) setView({sites, site, bucket, data, saved: sent});
    } catch (cause) {
      if (active.current === task) setView({sites, site, bucket, saved: sent && !task.writing,
        error: {status: cause?.status, writing: sent && task.writing, operation}});
    } finally {
      if (active.current === task) active.current = null;
    }
  }, [request]);

  useLayoutEffect(() => {
    load({focus: false});
    return () => {
      active.current?.controller.abort();
      active.current = null;
    };
  }, [load]);
  useLayoutEffect(() => shell?.registerList(() => load({sites, site})), [shell, load, sites, site]);

  function open(panel, target) {
    setView({sites, site, data, panel, target});
    if (!panel) heading.current?.focus();
  }
  const cancel = () => open(null);
  const save = (change, check) => load({sites, site, change, check, operation: panel});
  // PUT replaces the full control list. Recheck the projection before overwriting
  // an edit from another client. The API has no conditional write operation.
  const unchanged = latest => JSON.stringify(latest.permissions.find(p => p.id === target.id)) === JSON.stringify(target);
  const title = {
    createBucket: t('Create bucket', 'バケットを作成'),
    deleteBucket: t('Delete bucket', 'バケットを削除'),
    createPermission: t('Create permission', 'パーミッションを作成'),
    editPermission: t('Edit permission', 'パーミッションを編集'),
    deletePermission: t('Delete permission', 'パーミッションを削除'),
    deleteAccount: t('Delete site account', 'サイトアカウントを削除'),
  }[panel] ?? (bucket ? t('Bucket usage', 'バケットの使用量') : t('Object Storage', 'オブジェクトストレージ'));
  return <section className="sakura-disks sakura-object-storage" aria-busy={!!pending}>
    <div className="sakura-title">
      <div><p className="sakura-breadcrumb">Sakura Cloud{(panel || bucket) && ' / ' + t('Object Storage', 'オブジェクトストレージ')}</p>
        <h1 ref={heading} tabIndex={-1}>{title}</h1></div>
      <span className="sakura-local-badge">{t('Local storage', 'ローカル保存')}</span>
    </div>
    <p className="sakura-boundary">{t('Manage site accounts, buckets and permissions here. Use the API for access keys and object operations.', 'サイトアカウント、バケット、パーミッションを管理できます。アクセスキーの管理とオブジェクトの操作には API を使用してください。')}</p>
    <div className="sakura-toolbar">
      {sites && <label>{t('Site', 'サイト')}<select value={site} disabled={!!panel || writing}
        onChange={event => load({sites, site: event.target.value, focus: false})}>
        {sites.map(s => <option key={s.id} value={s.id}>{t(s.display_name_en_us, s.display_name_ja)} ({s.id} / {s.region})</option>)}
      </select></label>}
      {bucket && <button onClick={() => load({sites, site})}>{t('Back to overview', '一覧に戻る')}</button>}
      {!panel && <button disabled={pending} onClick={() => load({sites, site, bucket})}>{t('Refresh', '更新')}</button>}
    </div>
    {saved && <p className="sakura-notice" role="status">{t('Changes saved.', '変更を保存しました。')}</p>}
    {pending && <p role="status">{writing ? t('Saving…', '保存中…') : t('Loading…', '読み込み中…')}</p>}
    {error && <Failure error={error}/>}
    {data && bucket && <Usage name={bucket} data={data}/>}
    {data && !bucket && !panel && <Overview data={data} open={open}
      createAccount={() => save(client => client.createAccount(site))}
      usage={name => load({sites, site, bucket: name})}/>}
    {panel === 'createBucket' && <BucketForm cancel={cancel} save={name => save(client => client.createBucket(site, name))}/>}
    {(panel === 'createPermission' || panel === 'editPermission') &&
      <PermissionForm buckets={data.buckets} permission={target} cancel={cancel} save={input => target
        ? save(client => client.updatePermission(site, target.id, input), unchanged)
        : save(client => client.createPermission(site, input))}/>}
    {panel === 'deleteAccount' && <ConfirmDelete cancel={cancel} target={data.account.resource_id}
      label={t('Confirm account ID', 'アカウント ID の確認')} remove={() => save(client => client.deleteAccount(site),
        latest => latest.account?.resource_id === data.account.resource_id && !latest.buckets.length)}>
      <p>{t('This also deletes all permissions and access keys on this site. Enter the account ID to confirm.', 'このサイトのパーミッションとアクセスキーもすべて削除します。確認のためアカウント ID を入力してください。')}</p>
    </ConfirmDelete>}
    {panel === 'deleteBucket' && <ConfirmDelete cancel={cancel} target={target.name}
      label={t('Confirm bucket name', 'バケット名の確認')} remove={() => save(client => client.deleteBucket(site, target.name),
        latest => latest.buckets.some(b => b.resource_id === target.resource_id && b.name === target.name))}>
      <p>{t('Only empty buckets can be deleted. This removes the bucket from all permissions. You cannot reuse its name until next month in Japan. Enter the bucket name to confirm.', '空のバケットだけ削除できます。すべてのパーミッションからこのバケットが外れ、日本時間の翌月まで同じ名前を再利用できません。確認のためバケット名を入力してください。')}</p>
    </ConfirmDelete>}
    {panel === 'deletePermission' && <ConfirmDelete cancel={cancel} target={String(target.id)}
      label={t('Confirm permission ID', 'パーミッション ID の確認')} remove={() => save(client => client.deletePermission(site, target.id), unchanged)}>
      <p><bdi>{target.display_name}</bdi></p>
      <p>{t('This also deletes the associated access key. Enter the permission ID to confirm.', '関連するアクセスキーも削除します。確認のためパーミッション ID を入力してください。')}</p>
    </ConfirmDelete>}
  </section>;
}
