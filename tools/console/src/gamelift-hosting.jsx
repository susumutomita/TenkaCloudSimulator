import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {OPERATING_SYSTEMS, acceptComputes, acceptList, acceptLocations, buildBody, call, computeBody, computeRequest, emptyFleetView,
  emptyPages, fleetBody, locationNames, pageInput, rejectFleet, switchFleet, when} from './gamelift-hosting.mjs';

// One section's request handling: its own abort controller, busy flag and
// error, so a later request in another section never hides this one's failure.
function useSection() {
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const current = useRef(null);
  useEffect(() => () => current.current?.abort(), []);
  const run = useCallback(async (action, success) => {
    if (current.current) return;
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
  const abort = useCallback(() => { current.current?.abort(); current.current = null; setBusy(false); }, []);
  return {busy, feedback, setFeedback, run, abort};
}

const code = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Builds, Anywhere fleets and registered computes on the native GameLift API.
// Every list is read from its own operation and paged with the NextToken the
// API returns; the generic catalog view leaves these native lists out.
export default function GameLiftHosting({region, request}) {
  const {t} = useLocale();
  const builds = useSection(), fleets = useSection(), computes = useSection();
  const [buildPages, setBuildPages] = useState(emptyPages);
  const [fleetPages, setFleetPages] = useState(emptyPages);
  const [view, setView] = useState(emptyFleetView);
  const viewRef = useRef(view);
  viewRef.current = view;
  const [buildForm, setBuildForm] = useState({name: '', version: '', os: OPERATING_SYSTEMS[0], bucket: '', key: '', role: ''});
  const [fleetForm, setFleetForm] = useState({name: '', locations: '', cost: ''});
  const [computeForm, setComputeForm] = useState({name: '', ip: '', location: ''});

  const loadBuilds = useCallback(async (index, signal) => {
    const pages = index === 0 ? emptyPages : buildPagesRef.current;
    const body = await call(request, region, 'ListBuilds', pageInput({}, pages, index), signal);
    setBuildPages(p => acceptList(index === 0 ? emptyPages : p, index, body.Builds || [], body.NextToken));
  }, [request, region]);
  const buildPagesRef = useRef(buildPages);
  buildPagesRef.current = buildPages;
  const fleetPagesRef = useRef(fleetPages);
  fleetPagesRef.current = fleetPages;
  const loadFleets = useCallback(async (index, signal) => {
    const pages = index === 0 ? emptyPages : fleetPagesRef.current;
    const body = await call(request, region, 'DescribeFleetAttributes', pageInput({}, pages, index), signal);
    setFleetPages(p => acceptList(index === 0 ? emptyPages : p, index, body.FleetAttributes || [], body.NextToken));
  }, [request, region]);

  // Loads one compute page of the given view; dropped if the fleet changed.
  const loadComputes = useCallback(async (target, index, signal) => {
    const pending = computeRequest(target, index);
    try {
      if (index === 0) {
        const names = [];
        let token;
        for (let page = 0; page < 20; page++) {
          const body = await call(request, region, 'DescribeFleetLocationAttributes', token ? {FleetId: target.fleet, NextToken: token} : {FleetId: target.fleet}, signal);
          names.push(...locationNames(body));
          if (!body.NextToken) break;
          token = body.NextToken;
        }
        setView(v => acceptLocations(v, pending, names));
      }
      const body = await call(request, region, 'ListCompute', pending.input, signal);
      setView(v => acceptComputes(v, pending, body.ComputeList || [], body.NextToken));
    } catch (error) {
      if (error.name !== 'AbortError') setView(v => rejectFleet(v, pending, error.message));
      throw error;
    }
  }, [request, region]);

  // Selecting a fleet aborts the previous fleet's load and clears its detail
  // before the new fleet's first page is requested.
  const openFleet = fleet => {
    computes.abort();
    const next = switchFleet(viewRef.current, fleet);
    viewRef.current = next; setView(next); computes.setFeedback(null);
    setComputeForm(f => ({...f, location: ''}));
    if (fleet) computes.run(signal => loadComputes(next, 0, signal));
  };

  useEffect(() => {
    builds.run(signal => loadBuilds(0, signal));
    fleets.run(signal => loadFleets(0, signal));
  }, [loadBuilds, loadFleets]); // eslint-disable-line react-hooks/exhaustive-deps

  const refusal = (section, parsed) => section.setFeedback({type: 'error', message: t(parsed.error, parsed.error)});
  const createBuild = () => {
    const parsed = buildBody(buildForm);
    if (parsed.error) return refusal(builds, parsed);
    builds.run(async signal => {
      await call(request, region, 'CreateBuild', parsed.body, signal);
      await loadBuilds(0, signal);
    }, t('Build created.', 'ビルドを作成しました。'));
  };
  const deleteBuild = id => builds.run(async signal => {
    await call(request, region, 'DeleteBuild', {BuildId: id}, signal);
    await loadBuilds(0, signal);
  }, t('Build deleted.', 'ビルドを削除しました。'));
  const createFleet = () => {
    const parsed = fleetBody(fleetForm);
    if (parsed.error) return refusal(fleets, parsed);
    fleets.run(async signal => {
      await call(request, region, 'CreateFleet', parsed.body, signal);
      await loadFleets(0, signal);
    }, t('Anywhere fleet created.', 'Anywhere フリートを作成しました。'));
  };
  const deleteFleet = id => fleets.run(async signal => {
    await call(request, region, 'DeleteFleet', {FleetId: id}, signal);
    if (viewRef.current.fleet === id) openFleet('');
    await loadFleets(0, signal);
  }, t('Fleet deleted with its computes.', 'フリートを登録済みコンピューティングと共に削除しました。'));
  const registerCompute = () => {
    const target = viewRef.current;
    const parsed = computeBody(target.fleet, computeForm);
    if (parsed.error) return refusal(computes, parsed);
    computes.run(async signal => {
      await call(request, region, 'RegisterCompute', parsed.body, signal);
      await loadComputes(target, 0, signal);
    }, t('Compute registered.', 'コンピューティングを登録しました。'));
  };
  const deregisterCompute = name => {
    const target = viewRef.current;
    computes.run(async signal => {
      await call(request, region, 'DeregisterCompute', {FleetId: target.fleet, ComputeName: name}, signal);
      await loadComputes(target, 0, signal);
    }, t('Compute deregistered.', 'コンピューティングの登録を解除しました。'));
  };

  const field = (state, setter, key, disabled) => ({value: state[key], disabled, onChange: ({detail}) => setter(c => ({...c, [key]: detail.value}))});
  const pager = (section, pages, load) => <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={section.busy || pages.page === 0} onClick={() => section.run(signal => load(pages.page - 1, signal))}>{t('Previous page', '前のページ')}</Button>
    <Button disabled={section.busy || !pages.tokens[pages.page + 1]} onClick={() => section.run(signal => load(pages.page + 1, signal))}>{t('Next page', '次のページ')}</Button>
  </SpaceBetween>;
  const alert = section => section.feedback && <Alert type={section.feedback.type}>{section.feedback.message}</Alert>;
  const selected = fleetPages.items.find(f => f.FleetId === view.fleet);

  return <Container header={<Header variant="h2" description={t('Builds are read from the local S3 store with their storage role. Anywhere fleets register your own computes. No game server process runs: a game session needs a process that the simulator operator reports, and is used through the API.',
    'ビルドはストレージロールでローカル S3 から読み取られます。Anywhere フリートには自分のコンピューティングを登録します。ゲームサーバープロセスは動作しません。ゲームセッションには、シミュレーターの運営者が報告したプロセスが必要で、API から使います。')}>
    {t('GameLift builds, fleets and computes', 'GameLift のビルド、フリート、コンピューティング')}</Header>}>
    <SpaceBetween size="l">
      <SpaceBetween size="s">
        {alert(builds)}
        <Table variant="embedded" items={buildPages.items} trackBy="BuildId" empty={t('No builds on this page', 'このページにビルドはありません')}
          header={<Header variant="h3" actions={<Button disabled={builds.busy} onClick={() => builds.run(signal => loadBuilds(0, signal))}>{t('Refresh', '更新')}</Button>}>{t('Builds', 'ビルド')}</Header>}
          footer={pager(builds, buildPages, loadBuilds)}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: b => b.Name},
            {id: 'version', header: t('Version', 'バージョン'), minWidth: 90, cell: b => b.Version},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 90, cell: b => b.Status},
            {id: 'os', header: t('Operating system', 'OS'), minWidth: 160, cell: b => b.OperatingSystem},
            {id: 'id', header: 'ID', minWidth: 300, cell: b => code(b.BuildId)},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: b => when(b.CreationTime)},
            {id: 'delete', header: '', minWidth: 90, cell: b => <Button variant="inline-link" disabled={builds.busy} ariaLabel={t('Delete build ', 'ビルドを削除 ') + b.BuildId} onClick={() => deleteBuild(b.BuildId)}>{t('Delete', '削除')}</Button>}]}/>
        <FormField label={t('Build name', 'ビルド名')}><Input {...field(buildForm, setBuildForm, 'name', builds.busy)}/></FormField>
        <FormField label={t('Version', 'バージョン')}><Input {...field(buildForm, setBuildForm, 'version', builds.busy)}/></FormField>
        <FormField label={t('Operating system', 'オペレーティングシステム')}><Select disabled={builds.busy} selectedOption={{value: buildForm.os, label: buildForm.os}}
          options={OPERATING_SYSTEMS.map(o => ({value: o, label: o}))} onChange={({detail}) => setBuildForm(f => ({...f, os: detail.selectedOption.value}))}/></FormField>
        <FormField label={t('S3 bucket', 'S3 バケット')}><Input {...field(buildForm, setBuildForm, 'bucket', builds.busy)}/></FormField>
        <FormField label={t('Build zip key', 'ビルド zip のキー')}><Input {...field(buildForm, setBuildForm, 'key', builds.busy)}/></FormField>
        <FormField label={t('Storage role ARN', 'ストレージロール ARN')}><Input {...field(buildForm, setBuildForm, 'role', builds.busy)}/></FormField>
        <Button disabled={builds.busy} onClick={createBuild}>{t('Create build', 'ビルドを作成')}</Button>
      </SpaceBetween>
      <SpaceBetween size="s">
        {alert(fleets)}
        <Table variant="embedded" items={fleetPages.items} trackBy="FleetId" empty={t('No fleets on this page', 'このページにフリートはありません')}
          header={<Header variant="h3" actions={<Button disabled={fleets.busy} onClick={() => fleets.run(signal => loadFleets(0, signal))}>{t('Refresh', '更新')}</Button>}>{t('Anywhere fleets', 'Anywhere フリート')}</Header>}
          footer={pager(fleets, fleetPages, loadFleets)}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: f => <Button variant="inline-link" ariaLabel={t('Open fleet ', 'フリートを開く ') + f.FleetId} onClick={() => openFleet(f.FleetId)}>{f.Name}</Button>},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 90, cell: f => f.Status},
            {id: 'id', header: 'ID', minWidth: 300, cell: f => code(f.FleetId)},
            {id: 'cost', header: t('Hourly cost', '時間あたりコスト'), minWidth: 110, cell: f => f.AnywhereConfiguration?.Cost ?? ''},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: f => when(f.CreationTime)},
            {id: 'delete', header: '', minWidth: 90, cell: f => <Button variant="inline-link" disabled={fleets.busy} ariaLabel={t('Delete fleet ', 'フリートを削除 ') + f.FleetId} onClick={() => deleteFleet(f.FleetId)}>{t('Delete', '削除')}</Button>}]}/>
        <FormField label={t('Fleet name', 'フリート名')}><Input {...field(fleetForm, setFleetForm, 'name', fleets.busy)}/></FormField>
        <FormField label={t('Custom locations', 'カスタムロケーション')} constraintText={t('Existing custom locations, separated by commas', '既存のカスタムロケーションをカンマで区切ります')}><Input {...field(fleetForm, setFleetForm, 'locations', fleets.busy)}/></FormField>
        <FormField label={t('Hourly cost (optional)', '時間あたりコスト (任意)')}><Input {...field(fleetForm, setFleetForm, 'cost', fleets.busy)}/></FormField>
        <Button disabled={fleets.busy} onClick={createFleet}>{t('Create Anywhere fleet', 'Anywhere フリートを作成')}</Button>
      </SpaceBetween>
      {view.fleet && <SpaceBetween size="s">
        {alert(computes)}
        {view.error && <Alert type="error">{view.error}</Alert>}
        <Table variant="embedded" items={view.computes.items} trackBy="ComputeName" empty={t('No computes on this page', 'このページにコンピューティングはありません')}
          header={<Header variant="h3" description={code(view.fleet)} actions={<Button disabled={computes.busy} onClick={() => openFleet(view.fleet)}>{t('Reload', '再読み込み')}</Button>}>
            {t('Registered computes of ', '登録済みコンピューティング: ') + (selected?.Name || view.fleet)}</Header>}
          footer={pager(computes, view.computes, (index, signal) => loadComputes(viewRef.current, index, signal))}
          columnDefinitions={[
            {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: c => c.ComputeName},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 90, cell: c => c.ComputeStatus},
            {id: 'ip', header: t('IP address', 'IP アドレス'), minWidth: 130, cell: c => c.IpAddress},
            {id: 'location', header: t('Location', 'ロケーション'), minWidth: 150, cell: c => c.Location},
            {id: 'created', header: t('Registered', '登録日時'), minWidth: 200, cell: c => when(c.CreationTime)},
            {id: 'delete', header: '', minWidth: 110, cell: c => <Button variant="inline-link" disabled={computes.busy} ariaLabel={t('Deregister compute ', 'コンピューティングの登録解除 ') + c.ComputeName} onClick={() => deregisterCompute(c.ComputeName)}>{t('Deregister', '登録解除')}</Button>}]}/>
        <FormField label={t('Compute name', 'コンピューティング名')}><Input {...field(computeForm, setComputeForm, 'name', computes.busy)}/></FormField>
        <FormField label={t('IP address', 'IP アドレス')}><Input {...field(computeForm, setComputeForm, 'ip', computes.busy)}/></FormField>
        <FormField label={t('Location', 'ロケーション')}><Select disabled={computes.busy || !view.locations.length} placeholder={t('Choose', '選択')}
          selectedOption={computeForm.location ? {value: computeForm.location, label: computeForm.location} : null}
          options={view.locations.map(l => ({value: l, label: l}))} onChange={({detail}) => setComputeForm(f => ({...f, location: detail.selectedOption.value}))}/></FormField>
        <Button disabled={computes.busy} onClick={registerCompute}>{t('Register compute', 'コンピューティングを登録')}</Button>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
