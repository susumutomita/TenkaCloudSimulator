import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {INSTANCES, KINDS, SERVICE, canCreateInstance, canDeleteInstance, canDeletePackage, canDisable, canEnable, canReadDescriptor, canUpload,
  descriptorResult, errorText, failureAnswer, itemPath, listAll, parseBody, regionSession, selectPackage, updateBody} from './tnb-packages.mjs';

// Package onboarding and network instance records of Telco Network Builder.
// Nothing is instantiated: instances stay NOT_INSTANTIATED.
export default function TelcoNetworkBuilder({region, request, onPending}) {
  const {t} = useLocale();
  const [packages, setPackages] = useState([]);
  const [instances, setInstances] = useState([]);
  const [listError, setListError] = useState(null);
  const [selected, setSelected] = useState(null);
  const [view, setView] = useState(selectPackage('', ''));
  const [instance, setInstance] = useState(null);
  const [instanceName, setInstanceName] = useState('');
  const [notice, setNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const [listing, setListing] = useState(false);
  const file = useRef(null);
  const active = useRef(null);
  const regions = useRef(null);
  if (!regions.current) regions.current = regionSession();
  useEffect(() => () => { if (active.current) { active.current.abort(); active.current = null; onPending?.(false); } }, []);

  async function call(path, init, controller) {
    let response;
    try {
      response = await request(path, {...init, signal: controller.signal,
        headers: {...(init.headers || {}), 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    } catch (error) {
      return failureAnswer(error);
    }
    const text = await response.text();
    return {status: response.status, ok: response.ok, text, body: init.raw ? {} : parseBody(text)};
  }

  // run serializes requests; a failure is shown in the notice.
  async function run(task) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setNotice(null);
    try {
      await task(controller);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') setNotice({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  // A Region change aborts whatever is in flight; only the latest list may
  // update the panel, and selections that no longer exist are cleared.
  async function load(reset) {
    if (active.current) { active.current.abort(); active.current = null; setBusy(false); onPending?.(false); }
    const session = regions.current.begin(region);
    if (reset) { setPackages([]); setInstances([]); setListError(null); setSelected(null); setInstance(null); setView(selectPackage('', '')); }
    setListing(true);
    try {
      const lists = await listAll(request, region, session.controller.signal);
      if (!regions.current.isCurrent(session)) return;
      setListError(null); setPackages(lists.packages); setInstances(lists.instances);
      setSelected(old => old && lists.packages.find(p => p.kind === old.kind && p.id === old.id) || null);
      setInstance(old => old && lists.instances.find(i => i.id === old.id) || null);
      setView(state => lists.packages.some(p => p.kind === state.kind && p.id === state.id) ? state : selectPackage('', ''));
    } catch (error) {
      if (!regions.current.isCurrent(session)) return;
      setListError(error.message); setPackages([]); setInstances([]); setSelected(null); setInstance(null); setView(selectPackage('', ''));
    } finally {
      if (regions.current.isCurrent(session)) setListing(false);
    }
  }
  useEffect(() => { load(true); }, [region]);
  useEffect(() => () => regions.current.end(), []);

  const ok = (r) => { if (!r.ok) throw Error(errorText(r.status, r.body)); return r; };
  const refreshAfter = async (message) => { setNotice({type: 'success', message}); await load(false); };

  const choose = row => { setSelected(row); setView(selectPackage(row?.kind, row?.id)); if (file.current) file.current.value = ''; };

  const create = kind => run(async controller => {
    ok(await call(KINDS[kind].base, {method: 'POST', headers: {'Content-Type': 'application/json'}, body: '{}'}, controller));
    await refreshAfter(kind === 'function' ? t('Function package created', '関数パッケージを作成しました') : t('Network package created', 'ネットワークパッケージを作成しました'));
  });

  const upload = validate => run(async controller => {
    const row = selected, chosen = file.current?.files?.[0];
    if (!chosen) throw Error(t('Choose a .zip file first.', '先に .zip ファイルを選択してください。'));
    const bytes = new Uint8Array(await chosen.arrayBuffer());
    const k = KINDS[row.kind];
    ok(await call(itemPath(k.base, row.id, k.content + (validate ? '/validate' : '')), {method: 'PUT', headers: {'Content-Type': 'application/zip'}, body: bytes}, controller));
    if (validate) setNotice({type: 'success', message: t('The package content is valid. Nothing was stored.', 'パッケージの内容は有効です。何も保存していません。')});
    else await refreshAfter(t('Package content onboarded', 'パッケージの内容をオンボードしました'));
  });

  const setState = state => run(async controller => {
    const k = KINDS[selected.kind];
    ok(await call(itemPath(k.base, selected.id), {method: 'PATCH', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(updateBody(selected.kind, state))}, controller));
    await refreshAfter(state === 'ENABLED' ? t('Package enabled', 'パッケージを有効にしました') : t('Package disabled', 'パッケージを無効にしました'));
  });

  const removePackage = () => run(async controller => {
    ok(await call(itemPath(KINDS[selected.kind].base, selected.id), {method: 'DELETE'}, controller));
    choose(null);
    await refreshAfter(t('Package deleted', 'パッケージを削除しました'));
  });

  const readDescriptor = () => {
    const {kind, id} = selected;
    run(async controller => {
      const r = await call(itemPath(KINDS[kind].base, id, KINDS[kind].descriptor), {method: 'GET', headers: {Accept: 'text/plain'}, raw: true}, controller);
      setView(state => descriptorResult(state, kind, id, r.status, r.ok ? r.text : r.body.message));
    });
  };

  const createInstance = () => run(async controller => {
    ok(await call(INSTANCES, {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({nsdInfoId: selected.id, nsName: instanceName.trim()})}, controller));
    setInstanceName('');
    await refreshAfter(t('Network instance created (not instantiated)', 'ネットワークインスタンスを作成しました (インスタンス化はしていません)'));
  });

  const removeInstance = () => run(async controller => {
    ok(await call(itemPath(INSTANCES, instance.id), {method: 'DELETE'}, controller));
    setInstance(null);
    await refreshAfter(t('Network instance deleted', 'ネットワークインスタンスを削除しました'));
  });

  const kindLabel = kind => kind === 'function' ? t('Function', '関数') : t('Network', 'ネットワーク');
  const off = busy || listing;
  return <Container header={<Header variant="h2" description={t('Onboard CSAR packages and keep network instance records. No network is instantiated, updated or terminated.', 'CSAR パッケージをオンボードし、ネットワークインスタンスの記録を保持します。ネットワークのインスタンス化、更新、終了は行いません。')}
    actions={<Button disabled={off} onClick={() => load(false)}>{t('Refresh', '更新')}</Button>}>{t('Telco Network Builder packages', 'Telco Network Builder パッケージ')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error">{listError}</Alert>}
      {notice && <Alert type={notice.type}>{notice.message}</Alert>}
      <Table items={packages} trackBy={r => r.kind + '/' + r.id} variant="embedded" selectionType="single"
        ariaLabels={{tableLabel: t('Onboarding packages', 'オンボーディングパッケージ'), itemSelectionLabel: (_, r) => r.id, selectionGroupLabel: t('Package selection', 'パッケージの選択')}}
        selectedItems={selected ? [selected] : []} onSelectionChange={({detail}) => choose(detail.selectedItems[0] || null)} isItemDisabled={() => off}
        empty={<Box>{t('No packages in this Region', 'このリージョンにパッケージはありません')}</Box>}
        header={<Header variant="h3" counter={'(' + packages.length + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={off} onClick={() => create('function')}>{t('Create function package', '関数パッケージを作成')}</Button>
          <Button disabled={off} onClick={() => create('network')}>{t('Create network package', 'ネットワークパッケージを作成')}</Button>
        </SpaceBetween>}>{t('Packages', 'パッケージ')}</Header>}
        columnDefinitions={[{id: 'kind', header: t('Kind', '種類'), cell: r => kindLabel(r.kind)},
          {id: 'id', header: 'ID', cell: r => r.id, minWidth: 180},
          {id: 'name', header: t('Name', '名前'), cell: r => r.name},
          {id: 'onboarding', header: t('Onboarding', 'オンボーディング'), cell: r => r.onboarding},
          {id: 'operational', header: t('Operational', '運用状態'), cell: r => r.operational},
          {id: 'usage', header: t('Usage', '使用状態'), cell: r => r.usage}]}/>
      {selected && <SpaceBetween size="s">
        {canUpload(selected) && <FormField label={t('Package content (.zip CSAR)', 'パッケージの内容 (.zip CSAR)')}
          description={t('Validate checks the archive without storing it; Upload onboards it.', '検証は保存せずにアーカイブを確認し、アップロードはオンボードします。')}>
          <SpaceBetween direction="horizontal" size="xs">
            <input type="file" accept=".zip,application/zip" ref={file} disabled={off} aria-label={t('Package file', 'パッケージファイル')}/>
            <Button disabled={off} onClick={() => upload(true)}>{t('Validate', '検証')}</Button>
            <Button variant="primary" disabled={off} onClick={() => upload(false)}>{t('Upload', 'アップロード')}</Button>
          </SpaceBetween>
        </FormField>}
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={off || !canEnable(selected)} onClick={() => setState('ENABLED')}>{t('Enable', '有効化')}</Button>
          <Button disabled={off || !canDisable(selected)} onClick={() => setState('DISABLED')}>{t('Disable', '無効化')}</Button>
          <Button disabled={off || !canReadDescriptor(selected)} onClick={readDescriptor}>{t('Show descriptor', '記述子を表示')}</Button>
          <Button disabled={off || !canDeletePackage(selected)} onClick={removePackage}>{t('Delete package', 'パッケージを削除')}</Button>
        </SpaceBetween>
        {view.descriptorError && <Alert type="error">{view.descriptorError}</Alert>}
        {view.descriptor !== null && <FormField label={selected.kind === 'function' ? 'VNFD' : 'NSD'}>
          <Textarea value={view.descriptor} rows={12} readOnly/>
        </FormField>}
        {selected.kind === 'network' && <FormField label={t('New network instance name', '新しいネットワークインスタンス名')}
          description={canCreateInstance(selected) ? null : t('Needs an onboarded and enabled network package.', 'オンボード済みで有効なネットワークパッケージが必要です。')}
          secondaryControl={<Button disabled={off || !canCreateInstance(selected) || !instanceName.trim()} onClick={createInstance}>{t('Create network instance', 'ネットワークインスタンスを作成')}</Button>}>
          <Input value={instanceName} disabled={off} onChange={({detail}) => setInstanceName(detail.value)}/>
        </FormField>}
      </SpaceBetween>}
      <Table items={instances} trackBy="id" variant="embedded" selectionType="single"
        ariaLabels={{tableLabel: t('Network instance records', 'ネットワークインスタンスの記録'), itemSelectionLabel: (_, r) => r.id, selectionGroupLabel: t('Instance selection', 'インスタンスの選択')}}
        selectedItems={instance ? [instance] : []} onSelectionChange={({detail}) => setInstance(detail.selectedItems[0] || null)} isItemDisabled={() => off}
        empty={<Box>{t('No network instances in this Region', 'このリージョンにネットワークインスタンスはありません')}</Box>}
        header={<Header variant="h3" counter={'(' + instances.length + ')'}
          actions={<Button disabled={off || !canDeleteInstance(instance)} onClick={removeInstance}>{t('Delete network instance', 'ネットワークインスタンスを削除')}</Button>}>{t('Network instances', 'ネットワークインスタンス')}</Header>}
        columnDefinitions={[{id: 'id', header: 'ID', cell: r => r.id, minWidth: 180},
          {id: 'name', header: t('Name', '名前'), cell: r => r.nsInstanceName},
          {id: 'package', header: t('Network package', 'ネットワークパッケージ'), cell: r => r.nsdInfoId},
          {id: 'state', header: t('State', '状態'), cell: r => r.nsState}]}/>
    </SpaceBetween>
  </Container>;
}
