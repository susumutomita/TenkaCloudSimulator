import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {addableLocations, applicationRows, associable, call, groupPath, listAll, loaded, locationBody, select} from './gameliftstreams-groups.mjs';

// Locations and application associations of a stream group. Applications
// and stream groups themselves are created and deleted in the catalog view.
export default function GameLiftStreamsGroups({region, request, onPending}) {
  const {t} = useLocale();
  const [groups, setGroups] = useState([]);
  const [applications, setApplications] = useState([]);
  const [listError, setListError] = useState(null);
  const [group, setGroup] = useState(select(''));
  const [app, setApp] = useState('');
  const [form, setForm] = useState({location: '', alwaysOn: '', onDemand: ''});
  const [notice, setNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => { active.current?.abort(); active.current = null; onPending?.(false); }, []);

  // run serializes requests; a newer one aborts the older.
  async function run(task, onError) {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true);
    try {
      await task(controller.signal);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') onError(error.message);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  const refresh = async (signal, id) => {
    const [g, a] = [await listAll(request, region, '/streamgroups', signal), await listAll(request, region, '/applications', signal)];
    setListError(null); setGroups(g); setApplications(a);
    if (id && g.some(x => x.Id === id)) {
      const detail = await call(request, region, 'GET', groupPath(id), undefined, signal);
      setGroup(state => loaded(state, id, detail, null));
    } else setGroup(select(''));
  };
  const loadLists = () => run(signal => refresh(signal, group.id), message => { setListError(message); setGroups([]); setApplications([]); });
  useEffect(() => { loadLists(); }, [region]);

  const choose = id => {
    setGroup(select(id)); setNotice(null); setApp(''); setForm({location: '', alwaysOn: '', onDemand: ''});
    if (id) run(signal => call(request, region, 'GET', groupPath(id), undefined, signal).then(detail => setGroup(state => loaded(state, id, detail, null))),
      message => setGroup(state => loaded(state, id, null, message)));
  };
  // change runs one write on the selected group and re-reads everything.
  const change = (method, suffix, body, done) => run(async signal => {
    const id = group.id;
    await call(request, region, method, groupPath(id, suffix), body, signal);
    await refresh(signal, id);
    setNotice({type: 'success', message: done});
  }, message => setNotice({type: 'error', message}));

  const detail = group.status === 'loaded' ? group.detail : null;
  const addLocation = () => {
    const {body, error} = locationBody(detail.StreamClass, form);
    if (error) { setNotice({type: 'error', message: error}); return; }
    change('POST', '/locations', body, t('Location added', 'ロケーションを追加しました'));
  };
  const groupOptions = groups.map(g => ({value: g.Id, label: (g.Description || g.Id) + ' (' + g.Id + ', ' + g.Status + ')'}));
  const appOptions = associable(detail, applications).map(a => ({value: a.Arn, label: (a.Description || a.Id) + ' (' + a.Id + ')'}));
  const locationOptions = addableLocations(detail).map(l => ({value: l, label: l}));
  return <Container header={<Header variant="h2" description={t('Stream groups keep their locations, capacities and applications. No compute is provisioned and no stream session can start: media streaming is not simulated.',
    'ストリームグループはロケーション、キャパシティ、アプリケーションを保持します。コンピュートは確保されず、ストリームセッションは開始できません（メディアストリーミングはシミュレートしません）。')}
    actions={<Button disabled={busy} onClick={loadLists}>{t('Refresh', '更新')}</Button>}>{t('Stream group locations and applications', 'ストリームグループのロケーションとアプリケーション')}</Header>}>
    <SpaceBetween size="l">
      {listError && <Alert type="error">{listError}</Alert>}
      <FormField label={t('Stream group', 'ストリームグループ')} errorText={group.error}>
        <Select selectedOption={groupOptions.find(o => o.value === group.id) || null} options={groupOptions} disabled={busy || !groupOptions.length}
          placeholder={t('Choose a stream group', 'ストリームグループを選択')} onChange={({detail}) => choose(detail.selectedOption.value)}/>
      </FormField>
      {detail && <SpaceBetween size="m">
        <Box>{t('Status: ', 'ステータス: ') + detail.Status + ' · ' + detail.StreamClass}</Box>
        <Table items={detail.LocationStates || []} trackBy="LocationName" variant="embedded" empty={<Box>{t('No locations', 'ロケーションはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + (detail.LocationStates || []).length + ')'}>{t('Locations', 'ロケーション')}</Header>}
          columnDefinitions={[{id: 'name', header: t('Location', 'ロケーション'), cell: r => r.LocationName + (r.LocationName === region ? t(' (primary)', '（プライマリ）') : ''), minWidth: 160},
            {id: 'status', header: t('Status', 'ステータス'), cell: r => r.Status, minWidth: 100},
            {id: 'always', header: t('Always-on', '常時オン'), cell: r => r.AlwaysOnCapacity, minWidth: 90},
            {id: 'demand', header: t('On-demand', 'オンデマンド'), cell: r => r.OnDemandCapacity, minWidth: 100},
            {id: 'actions', header: t('Actions', '操作'), minWidth: 100, cell: r => r.LocationName === region ? '' :
              <Button variant="inline-link" disabled={busy} onClick={() => change('DELETE', '/locations?locations=' + encodeURIComponent(r.LocationName), undefined, t('Location removed', 'ロケーションを削除しました'))}>{t('Remove', '削除')}</Button>}]}/>
        <SpaceBetween size="xs" direction="horizontal">
          <FormField label={t('Location to add', '追加するロケーション')}>
            <Select selectedOption={locationOptions.find(o => o.value === form.location) || null} options={locationOptions} disabled={busy}
              placeholder={t('Choose a location', 'ロケーションを選択')} onChange={({detail}) => setForm(f => ({...f, location: detail.selectedOption.value}))}/>
          </FormField>
          <FormField label={t('Always-on capacity', '常時オンのキャパシティ')}><Input value={form.alwaysOn} disabled={busy} inputMode="numeric" onChange={({detail}) => setForm(f => ({...f, alwaysOn: detail.value}))}/></FormField>
          <FormField label={t('On-demand capacity', 'オンデマンドのキャパシティ')}><Input value={form.onDemand} disabled={busy} inputMode="numeric" onChange={({detail}) => setForm(f => ({...f, onDemand: detail.value}))}/></FormField>
        </SpaceBetween>
        <Button disabled={busy} onClick={addLocation}>{t('Add location', 'ロケーションを追加')}</Button>
        <Table items={applicationRows(detail, applications)} trackBy="arn" variant="embedded" empty={<Box>{t('No associated applications', '関連付けられたアプリケーションはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + (detail.AssociatedApplications || []).length + ')'}>{t('Applications', 'アプリケーション')}</Header>}
          columnDefinitions={[{id: 'id', header: 'ID', cell: r => r.id + (r.isDefault ? t(' (default)', '（デフォルト）') : ''), minWidth: 160},
            {id: 'description', header: t('Description', '説明'), cell: r => r.description, minWidth: 140},
            {id: 'actions', header: t('Actions', '操作'), minWidth: 200, cell: r => <SpaceBetween size="xs" direction="horizontal">
              {!r.isDefault && <Button variant="inline-link" disabled={busy} onClick={() => change('PATCH', '', {DefaultApplicationIdentifier: r.arn}, t('Default application set', 'デフォルトアプリケーションを設定しました'))}>{t('Make default', 'デフォルトにする')}</Button>}
              <Button variant="inline-link" disabled={busy} onClick={() => change('POST', '/disassociations', {ApplicationIdentifiers: [r.arn]}, t('Application disassociated', 'アプリケーションの関連付けを解除しました'))}>{t('Disassociate', '関連付けを解除')}</Button>
            </SpaceBetween>}]}/>
        <FormField label={t('Associate a READY application', 'READY のアプリケーションを関連付け')}>
          <Select selectedOption={appOptions.find(o => o.value === app) || null} options={appOptions} disabled={busy || !appOptions.length}
            placeholder={t('Choose an application', 'アプリケーションを選択')} onChange={({detail}) => setApp(detail.selectedOption.value)}/>
        </FormField>
        <Button disabled={busy || !app} onClick={() => { const arn = app; setApp(''); change('POST', '/associations', {ApplicationIdentifiers: [arn]}, t('Application associated', 'アプリケーションを関連付けました')); }}>{t('Associate', '関連付け')}</Button>
      </SpaceBetween>}
      {notice && <Alert type={notice.type}>{notice.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
