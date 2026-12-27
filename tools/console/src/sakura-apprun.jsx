import React, {useCallback, useContext, useLayoutEffect, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {SakuraNavigation} from './sakura-console.jsx';
import {appRunClient} from './sakura-apprun.mjs';

const settings = [
  ['port', 'Port', 'ポート', 1, 65535, 8080],
  ['timeout_seconds', 'Timeout (seconds)', 'タイムアウト（秒）', 1, 300, 60],
  ['min_scale', 'Minimum instances', '最小インスタンス数', 0, 10, 0],
  ['max_scale', 'Maximum instances', '最大インスタンス数', 1, 10, 1],
  ['scale_target_concurrency', 'Target concurrency', '目標同時リクエスト数', 50, 200, 100],
];
const plans = ['0.5/1Gi', '1/1Gi', '1/2Gi', '2/2Gi', '2/4Gi'];

function SettingsForm({app, onSave, onCancel}) {
  const {t} = useLocale();
  const [error, setError] = useState('');
  function submit(event) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const numbers = Object.fromEntries(settings.map(([key]) => [key, Number(form.get(key))]));
    if (numbers.min_scale > numbers.max_scale) return setError('scale');
    if ([8008, 8012, 8013, 8022, 8443, 9090, 9091].includes(numbers.port)) return setError('port');
    if (app) {
      // A component PATCH would replace fields that this form cannot edit.
      const changes = Object.fromEntries(Object.entries(numbers).filter(([key, value]) => value !== app[key]));
      if (!Object.keys(changes).length) return setError('unchanged');
      return onSave(changes);
    }
    const [max_cpu, max_memory] = form.get('plan').split('/');
    const text = Object.fromEntries(['name', 'component', 'image'].map(key => [key, form.get(key).trim()]));
    if (Object.values(text).some(value => !value || /[\x00-\x1f\x7f]/.test(value))) return setError('empty');
    onSave({...text, max_cpu, max_memory, ...numbers});
  }
  return <form className="sakura-form" onSubmit={submit} onChange={() => setError('')}>
    {!app && <fieldset>
      <legend>{t('Application', 'アプリケーション')}</legend>
      <label>{t('Application name', 'アプリケーション名')}<input autoFocus required name="name" maxLength={255}/></label>
      <label>{t('Component name', 'コンポーネント名')}<input required name="component" defaultValue="web" maxLength={255}/></label>
      <label>{t('Container image', 'コンテナイメージ')}<input required name="image" maxLength={128} placeholder="example.sakuracr.jp/web:1"/></label>
      <label>{t('vCPU and memory', 'vCPU とメモリ')}<select name="plan">
        {plans.map(plan => <option key={plan} value={plan}>{plan.replace('/', ' vCPU / ')}</option>)}
      </select></label>
    </fieldset>}
    <fieldset>
      <legend>{t('Request and scaling settings', 'リクエストとスケールの設定')}</legend>
      {app && <p>{t('Saving a change creates a version. After five versions, the oldest one without pinned traffic is removed.', '変更するとバージョンが増えます。5件を超えると、トラフィックが固定されていない最も古いバージョンが削除されます。')}</p>}
      <div className="apprun-fields">
        {settings.map(([key, en, ja, min, max, initial]) => <label key={key}>{t(en, ja)}
          <input name={key} type="number" autoFocus={!!app && key === 'port'} required min={min} max={max} defaultValue={app?.[key] ?? initial}/>
          <small aria-hidden="true">{min} – {max}</small>
        </label>)}
      </div>
    </fieldset>
    {error && <p className="sakura-error" role="alert">{{
      port: t('This port is reserved. Choose another port.', '予約済みです。別のポートを選んでください。'),
      scale: t('Minimum instances cannot exceed the maximum.', '最小インスタンス数は最大インスタンス数以下にしてください。'),
      unchanged: t('Change a setting before saving.', '設定を変更してから保存してください。'),
      empty: t('Enter the application name, component name and image without control characters.', 'アプリケーション名、コンポーネント名、イメージを制御文字なしで入力してください。'),
    }[error]}</p>}
    <div className="sakura-actions">
      <button type="button" onClick={onCancel}>{t('Cancel', 'キャンセル')}</button>
      <button className="sakura-primary" type="submit">{app ? t('Save changes', '変更を保存') : t('Create', '作成')}</button>
    </div>
  </form>;
}

function ConfirmDelete({app, onDelete, onCancel}) {
  const {t} = useLocale();
  const [name, setName] = useState('');
  if (/[\x00-\x1f\x7f]/.test(app.name)) return <>
    <p role="alert" className="sakura-error">{t('Use the API to delete an application whose name contains control characters.', '名前に制御文字を含むアプリケーションは API から削除してください。')}</p>
    <button type="button" onClick={onCancel}>{t('Cancel', 'キャンセル')}</button>
  </>;
  return <form className="sakura-form" onSubmit={event => {
    event.preventDefault();
    if (name === app.name) onDelete();
  }}>
    <p>{t('This deletes all versions and traffic settings. To confirm, enter the application name.', '全バージョンとトラフィック設定が削除されます。確認のため、アプリケーション名を入力してください。')}</p>
    <strong><bdi>{app.name}</bdi></strong>
    <label>{t('Confirm application name', 'アプリケーション名の確認')}<input required autoFocus autoComplete="off" value={name} onChange={event => setName(event.target.value)}/></label>
    <div className="sakura-actions">
      <button type="button" onClick={onCancel}>{t('Cancel', 'キャンセル')}</button>
      <button className="sakura-danger" type="submit" disabled={name !== app.name}>{t('Delete', '削除')}</button>
    </div>
  </form>;
}

function Applications({data, open, create}) {
  const {t} = useLocale();
  return <>
    <div className="sakura-toolbar">
      <button type="button" className="sakura-primary" disabled={data.apps.length >= data.limit} onClick={create}>{t('Create application', 'アプリケーション作成')}</button>
      <span>{t('Applications', 'アプリケーション数')} {data.apps.length} / {data.limit}</span>
    </div>
    {!data.apps.length ? <p>{t('No applications yet.', 'アプリケーションがありません。')}</p> :
      <div className="sakura-table-wrap"><table>
        <caption>{t('Saved applications', '保存済みのアプリケーション')}</caption>
        <thead><tr><th scope="col">{t('Name', '名前')}</th><th scope="col">{t('Status', 'ステータス')}</th><th scope="col">{t('Created', '作成日時')}</th></tr></thead>
        <tbody>{data.apps.map(app => <tr key={app.id}>
          <th scope="row"><button type="button" className="sakura-name" onClick={() => open(app.id)}><bdi>{app.name}</bdi></button></th>
          <td>{app.status}</td><td><Created at={app.created_at}/></td>
        </tr>)}</tbody>
      </table></div>}
  </>;
}

function Created({at}) {
  const {locale} = useLocale();
  return <time dateTime={at}>{new Date(at).toLocaleString(locale, {dateStyle: 'medium', timeStyle: 'short'})}</time>;
}

function Application({data: {app, versions, traffic}, edit, remove}) {
  const {t} = useLocale();
  return <>
    <div className="sakura-toolbar">
      <button type="button" className="sakura-primary" onClick={edit}>{t('Edit settings', '設定を編集')}</button>
      <button type="button" onClick={remove}>{t('Delete application', 'アプリケーションを削除')}</button>
    </div>
    <dl className="sakura-properties">
      <dt>{t('Application ID', 'アプリケーション ID')}</dt><dd>{app.id}</dd>
      <dt>{t('Status', 'ステータス')}</dt><dd>{app.status}</dd>
      <dt>{t('Created', '作成日時')}</dt><dd><Created at={app.created_at}/></dd>
      <dt>{t('Component', 'コンポーネント')}</dt><dd><bdi>{app.component}</bdi></dd>
      <dt>{t('Container image', 'コンテナイメージ')}</dt><dd><bdi>{app.image}</bdi></dd>
      <dt>{t('vCPU and memory', 'vCPU とメモリ')}</dt><dd>{app.max_cpu} vCPU / {app.max_memory}</dd>
      {settings.map(([key, en, ja]) => <React.Fragment key={key}>
        <dt>{t(en, ja)}</dt><dd>{app[key]}</dd>
      </React.Fragment>)}
    </dl>
    <h2>{t('Versions', 'バージョン')}</h2>
    <p>{t('Traffic percentages are saved settings. No requests are routed.', 'トラフィックの割合は設定値です。リクエストの振り分けは行いません。')}</p>
    <div className="sakura-table-wrap"><table>
      <thead><tr><th scope="col">{t('Version', 'バージョン名')}</th><th scope="col">{t('Created', '作成日時')}</th><th scope="col">{t('Traffic', 'トラフィック')}</th></tr></thead>
      <tbody>{versions.map(version => {
        const targets = traffic.filter(target => target.version_name === version.name);
        return <tr key={version.id}>
          <th scope="row"><bdi>{version.name}</bdi></th><td><Created at={version.created_at}/></td>
          <td>{targets.length ? targets.map(target => <div key={String(target.is_latest_version)}>
            {target.percent}% {target.is_latest_version ? t('Latest', '最新版に追従') : t('Pinned', '固定')}
          </div>) : '—'}</td>
        </tr>;
      })}</tbody>
    </table></div>
  </>;
}

// The root keys this page by principal and navigation. A response can update
// only the request that still owns the page, even if transport ignores abort.
export default function SakuraAppRun({request}) {
  const {t} = useLocale();
  const shell = useContext(SakuraNavigation);
  const current = useRef(null);
  const heading = useRef(null);
  const [view, setView] = useState({pending: true});
  const {id, data, pending, error, panel, writing, saved} = view;
  const app = data?.app;

  const show = useCallback(async (id, change, focus = true) => {
    if (current.current?.writing) return;
    current.current?.controller.abort();
    const controller = new AbortController();
    const task = {controller, writing: !!change};
    current.current = task;
    const client = appRunClient(request, controller.signal);
    setView({id, pending: true, writing: !!change});
    if (focus) heading.current?.focus();
    try {
      if (change) {
        id = await change(client);
        if (current.current !== task) return;
        task.writing = false;
        setView({id, pending: true, saved: true});
      }
      const data = id ? await client.detail(id) : await client.list();
      if (current.current === task) setView({id, data, saved: !!change});
    } catch (cause) {
      // A lost write response is ambiguous. Never resubmit it on Refresh.
      if (current.current === task) setView({id, saved: !!change && !task.writing,
        error: {status: cause?.status, writing: task.writing}});
    } finally {
      if (current.current === task) current.current = null;
    }
  }, [request]);

  useLayoutEffect(() => {
    show('', null, false);
    const unregister = shell?.registerList(() => show(''));
    return () => {
      unregister?.();
      current.current?.controller.abort();
      current.current = null;
    };
  }, [shell, show]);

  function closePanel() {
    setView({...view, panel: null});
    heading.current?.focus();
  }
  function errorText() {
    if (error.status === 403) return t('Access denied. Only the configured owner can manage AppRun.', 'アクセスが拒否されました。設定された所有者だけが AppRun を管理できます。');
    if (error.status === 404) return t('Application not found. Return to the application list.', 'アプリケーションが見つかりません。一覧に戻ってください。');
    if (error.status === 409) return t('This conflicts with saved settings. Refresh and check registration, application names and the limit.', '登録状況、アプリケーション名、または上限と競合しました。更新して確認してください。');
    if (error.status === 400) return t('The API rejected these settings. Refresh and check the values.', '設定が受け付けられませんでした。更新して入力値を確認してください。');
    if (error.writing) return t('The change could not be confirmed. Refresh to check the saved settings before trying again.', '変更結果を確認できませんでした。再試行する前に更新して保存状況を確認してください。');
    return t('Could not read the settings. Try Refresh.', '設定を読み取れませんでした。「更新」で再試行してください。');
  }
  const title = panel === 'create' ? t('Create application', 'アプリケーション作成')
    : panel === 'delete' ? t('Delete application', 'アプリケーションを削除')
    : panel === 'edit' ? t('Edit settings', '設定を編集')
    : app?.name ?? (id ? t('Application', 'アプリケーション') : t('Applications', 'アプリケーション一覧'));
  return <section className="sakura-disks sakura-apprun" aria-busy={!!pending}>
    <div className="sakura-title">
      <div><p className="sakura-breadcrumb">Sakura Cloud / {t('AppRun (shared)', 'AppRun 共用型')}</p>
        <h1 ref={heading} tabIndex={-1}><bdi>{title}</bdi></h1>
      </div>
      <span className="sakura-local-badge">{t('Configuration only', '設定のみ')}</span>
    </div>
    <p className="sakura-boundary">{t('Settings are saved locally. No container runs and no public URL is issued. Status stays UnHealthy.', '設定をローカルに保存します。コンテナは起動せず、公開 URL は発行されません。ステータスは常に UnHealthy です。')}</p>
    {!panel && <div className="sakura-toolbar">
      {id && <button type="button" disabled={writing} onClick={() => show('')}>{t('Back to applications', '一覧に戻る')}</button>}
      <button type="button" disabled={pending} onClick={() => show(id)}>{t('Refresh', '更新')}</button>
    </div>}
    {saved && <p className="sakura-notice" role="status">{t('Changes saved.', '変更を保存しました。')}</p>}
    {pending && <p role="status">{writing ? t('Saving…', '保存中…') : t('Loading…', '読み込み中…')}</p>}
    {error && <p className="sakura-error" role="alert">{error.status && <strong>HTTP {error.status} </strong>}{errorText()}</p>}
    {data === null && <>
      <p>{t('Register the configured owner to start saving applications in this local database.', '設定された所有者をこのローカルデータベースに登録すると、アプリケーションを保存できます。')}</p>
      <button type="button" className="sakura-primary" onClick={() => show('', async client => {
        await client.register();
        return '';
      })}>{t('Enable AppRun', 'AppRun を有効にする')}</button>
    </>}
    {data && !app && !panel && <Applications data={data} open={show} create={() => setView({data, panel: 'create'})}/>}
    {app && !panel && <Application data={data} edit={() => setView({id, data, panel: 'edit'})} remove={() => setView({id, data, panel: 'delete'})}/>}
    {panel === 'delete' && <ConfirmDelete app={app} onCancel={closePanel} onDelete={() => show(id, async client => {
      await client.remove(id);
      return '';
    })}/>}
    {(panel === 'create' || panel === 'edit') && <>
      {app && <p><bdi>{app.name}</bdi></p>}
      <SettingsForm app={app} onCancel={closePanel} onSave={values => show(id, async client => {
        if (!app) return client.create(values);
        await client.update(id, values);
        return id;
      })}/>
    </>}
  </section>;
}
