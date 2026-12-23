import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import RadioGroup from '@cloudscape-design/components/radio-group';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {SERVICE, batchFailures, canWrite, collectPages, errorText, eventRows, eventsPath, failureAnswer, fenceRows, geometryInput, linkableCollections, pageBody, parseBody,
  placeRows, positionRows, sectionResult, selectResource} from './location-tracking.mjs';

// Geofences of one collection, positions and linked collections of one
// tracker, a text search of one place index, and the local geofence event
// log. The resources themselves are created and deleted in the catalog view.
export default function LocationTracking({region, request, onPending}) {
  const {t} = useLocale();
  const [collections, setCollections] = useState([]);
  const [trackers, setTrackers] = useState([]);
  const [listError, setListError] = useState(null);
  const [fences, setFences] = useState(selectResource(''));
  const [positions, setPositions] = useState(selectResource(''));
  const [consumers, setConsumers] = useState(selectResource(''));
  const [fenceForm, setFenceForm] = useState({id: '', kind: 'polygon', ring: '', lon: '', lat: '', radius: ''});
  const [positionForm, setPositionForm] = useState({device: '', lon: '', lat: ''});
  const [fenceNotice, setFenceNotice] = useState(null);
  const [trackerNotice, setTrackerNotice] = useState(null);
  const [events, setEvents] = useState({items: [], error: null});
  const [linkChoice, setLinkChoice] = useState(null);
  const [indexes, setIndexes] = useState([]);
  const [places, setPlaces] = useState(selectResource(''));
  const [placeText, setPlaceText] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => { active.current?.abort(); active.current = null; onPending?.(false); }, []);

  async function call(path, init, signal) {
    let response;
    try {
      response = await request(path, {...init, signal, headers: {...(init.headers || {}), 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region,
        ...(init.body ? {'Content-Type': 'application/json'} : {})}});
    } catch (error) {
      if (error?.name === 'AbortError') throw error;
      return failureAnswer(error);
    }
    return {status: response.status, ok: response.ok, body: parseBody(await response.text())};
  }

  const list = (path, member, extra, signal) => collectPages(async token => {
    const r = await call(path, {method: 'POST', body: pageBody(token, extra)}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    return r.body;
  }, member);

  // run serializes requests and aborts the previous one; a failure is
  // reported only by the section that ran it.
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

  const loadLists = () => run(async signal => {
    // Its own section, read first: places and geofences each stay usable when the other is denied.
    await list('/places/v0/list-indexes', 'Entries', {}, signal).then(items => {
      setIndexes(items); setPlaces(state => items.some(x => x.IndexName === state.name) ? state : selectResource(''));
    }, error => { if (error.name === 'AbortError') throw error; setIndexes([]); setPlaces({...selectResource(''), error: error.message}); });
    const [c, k] = [await list('/geofencing/v0/list-collections', 'Entries', {}, signal), await list('/tracking/v0/list-trackers', 'Entries', {}, signal)];
    setListError(null); setCollections(c); setTrackers(k);
    setFences(state => c.some(x => x.CollectionName === state.name) ? state : selectResource(''));
    setPositions(state => k.some(x => x.TrackerName === state.name) ? state : selectResource(''));
    setConsumers(state => k.some(x => x.TrackerName === state.name) ? state : selectResource(''));
  }, message => { setListError(message); setCollections([]); setTrackers([]); });
  useEffect(() => { loadLists(); }, [region]);

  const loadFences = (name, signal) => list('/geofencing/v0/collections/' + encodeURIComponent(name) + '/list-geofences', 'Entries', {}, signal)
    .then(items => setFences(state => sectionResult(state, name, fenceRows(items), null)), error => {
      if (error.name === 'AbortError') throw error;
      setFences(state => sectionResult(state, name, [], error.message));
    });
  const loadTracker = async (name, signal) => {
    const base = '/tracking/v0/trackers/' + encodeURIComponent(name);
    await list(base + '/list-positions', 'Entries', {}, signal).then(items => setPositions(state => sectionResult(state, name, positionRows(items), null)),
      error => { if (error.name === 'AbortError') throw error; setPositions(state => sectionResult(state, name, [], error.message)); });
    await list(base + '/list-consumers', 'ConsumerArns', {}, signal).then(items => setConsumers(state => sectionResult(state, name, items.map(arn => ({key: arn, arn})), null)),
      error => { if (error.name === 'AbortError') throw error; setConsumers(state => sectionResult(state, name, [], error.message)); });
  };

  const chooseCollection = name => {
    setFences(selectResource(name)); setFenceNotice(null);
    if (name) run(signal => loadFences(name, signal), () => {});
  };
  const chooseTracker = name => {
    setPositions(selectResource(name)); setConsumers(selectResource(name)); setTrackerNotice(null);
    if (name) run(signal => loadTracker(name, signal), () => {});
  };

  const collection = fences.name;
  const putFence = () => run(async signal => {
    const name = collection;
    const geometry = geometryInput(fenceForm);
    const r = await call('/geofencing/v0/collections/' + encodeURIComponent(name) + '/geofences/' + encodeURIComponent(fenceForm.id.trim()),
      {method: 'PUT', body: JSON.stringify({Geometry: geometry})}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    await loadFences(name, signal);
    setFenceNotice({type: 'success', message: t('Geofence saved', 'ジオフェンスを保存しました')});
  }, message => setFenceNotice({type: 'error', message}));
  const deleteFence = id => run(async signal => {
    const name = collection;
    const r = await call('/geofencing/v0/collections/' + encodeURIComponent(name) + '/delete-geofences', {method: 'POST', body: JSON.stringify({GeofenceIds: [id]})}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    const failures = batchFailures(r.body, 'GeofenceId');
    await loadFences(name, signal);
    setFenceNotice(failures.length ? {type: 'error', message: failures.join('; ')} : {type: 'success', message: t('Geofence deleted', 'ジオフェンスを削除しました')});
  }, message => setFenceNotice({type: 'error', message}));

  const tracker = positions.name;
  const sendPosition = () => run(async signal => {
    const name = tracker;
    const lon = Number(positionForm.lon), lat = Number(positionForm.lat);
    if (!positionForm.device.trim() || positionForm.lon.trim() === '' || positionForm.lat.trim() === '' || !Number.isFinite(lon) || !Number.isFinite(lat)) {
      throw Error(t('Enter a device ID, a longitude and a latitude.', 'デバイス ID、経度、緯度を入力してください。'));
    }
    const update = {DeviceId: positionForm.device.trim(), SampleTime: new Date().toISOString(), Position: [lon, lat]};
    const r = await call('/tracking/v0/trackers/' + encodeURIComponent(name) + '/positions', {method: 'POST', body: JSON.stringify({Updates: [update]})}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    const failures = batchFailures(r.body, 'DeviceId');
    await loadTracker(name, signal);
    setTrackerNotice(failures.length ? {type: 'error', message: failures.join('; ')} : {type: 'success', message: t('Position sent', '位置を送信しました')});
  }, message => setTrackerNotice({type: 'error', message}));
  // List entries carry no ARN: the collection's own Describe supplies it.
  const linkCollection = collectionName => run(async signal => {
    const name = tracker;
    const described = await call('/geofencing/v0/collections/' + encodeURIComponent(collectionName), {method: 'GET'}, signal);
    if (!described.ok) throw Error(errorText(described.status, described.body));
    const arn = described.body.CollectionArn;
    const r = await call('/tracking/v0/trackers/' + encodeURIComponent(name) + '/consumers', {method: 'POST', body: JSON.stringify({ConsumerArn: arn})}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    await loadTracker(name, signal);
    setTrackerNotice({type: 'success', message: t('Collection linked', 'コレクションを関連付けました')});
  }, message => setTrackerNotice({type: 'error', message}));
  const unlinkCollection = arn => run(async signal => {
    const name = tracker;
    const r = await call('/tracking/v0/trackers/' + encodeURIComponent(name) + '/consumers/' + encodeURIComponent(arn), {method: 'DELETE'}, signal);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    await loadTracker(name, signal);
    setTrackerNotice({type: 'success', message: t('Collection unlinked', 'コレクションの関連付けを解除しました')});
  }, message => setTrackerNotice({type: 'error', message}));

  const searchPlaces = () => {
    const name = places.name;
    setPlaces(selectResource(name));
    run(async signal => {
      const r = await call('/places/v0/indexes/' + encodeURIComponent(name) + '/search/text', {method: 'POST', body: JSON.stringify({Text: placeText.trim()})}, signal);
      if (!r.ok) throw Error(errorText(r.status, r.body));
      setPlaces(state => sectionResult(state, name, placeRows(r.body.Results), null));
    }, message => setPlaces(state => sectionResult(state, name, [], message)));
  };

  const loadEvents = () => run(async signal => {
    const response = await request(eventsPath(region), {signal});
    setEvents({items: eventRows(JSON.parse(await response.text())), error: null});
  }, message => setEvents({items: [], error: message}));

  const collectionOptions = collections.map(c => ({value: c.CollectionName, label: c.CollectionName}));
  const trackerOptions = trackers.map(k => ({value: k.TrackerName, label: k.TrackerName + ' (' + (k.PositionFiltering || 'TimeBased') + ')'}));
  const indexOptions = indexes.map(x => ({value: x.IndexName, label: x.IndexName + ' (' + x.DataSource + ')'}));
  const linkable = linkableCollections(collections, consumers.items);
  return <Container header={<Header variant="h2" description={t('Geofences, device positions and ENTER and EXIT events evaluated locally. Events are kept here, not published to EventBridge. Maps and routes have no local map data.',
    'ローカルで評価するジオフェンス、デバイス位置、ENTER と EXIT のイベント。イベントは EventBridge へ送信せずここに保持します。マップとルートにはローカルの地図データがありません。')}
    actions={<Button disabled={busy} onClick={loadLists}>{t('Refresh', '更新')}</Button>}>{t('Geofences, trackers and places', 'ジオフェンス、トラッカー、場所')}</Header>}>
    <SpaceBetween size="l">
      {listError && <Alert type="error">{listError}</Alert>}
      <SpaceBetween size="s">
        <FormField label={t('Geofence collection', 'ジオフェンスコレクション')} errorText={fences.error}>
          <Select selectedOption={collectionOptions.find(o => o.value === collection) || null} disabled={busy || !collectionOptions.length} options={collectionOptions}
            placeholder={collectionOptions.length ? t('Choose a collection', 'コレクションを選択') : t('No collections in this Region', 'このリージョンにコレクションはありません')}
            onChange={({detail}) => chooseCollection(detail.selectedOption.value)}/>
        </FormField>
        {collection && <>
          <Table items={fences.items} trackBy="key" variant="embedded" loading={fences.status === 'loading'} empty={<Box>{t('No geofences', 'ジオフェンスはありません')}</Box>}
            header={<Header variant="h3" counter={'(' + fences.items.length + ')'}>{t('Geofences', 'ジオフェンス')}</Header>}
            columnDefinitions={[{id: 'id', header: t('Geofence ID', 'ジオフェンス ID'), cell: r => r.id, minWidth: 140},
              {id: 'geometry', header: t('Geometry', 'ジオメトリ'), cell: r => r.geometry, minWidth: 200},
              {id: 'properties', header: t('Properties', 'プロパティ'), cell: r => r.properties, minWidth: 140},
              {id: 'updated', header: t('Updated', '更新日時'), cell: r => r.updated, minWidth: 200},
              {id: 'actions', header: t('Actions', '操作'), cell: r => <Button variant="inline-link" disabled={busy || !canWrite(fences)} onClick={() => deleteFence(r.id)}>{t('Delete', '削除')}</Button>, minWidth: 100}]}/>
          <FormField label={t('Geofence ID', 'ジオフェンス ID')}><Input value={fenceForm.id} disabled={busy} onChange={({detail}) => setFenceForm(f => ({...f, id: detail.value}))}/></FormField>
          <FormField label={t('Geometry type', 'ジオメトリの種類')}>
            <RadioGroup value={fenceForm.kind} onChange={({detail}) => setFenceForm(f => ({...f, kind: detail.value}))}
              items={[{value: 'polygon', label: t('Polygon', 'ポリゴン')}, {value: 'circle', label: t('Circle', '円')}]}/>
          </FormField>
          {fenceForm.kind === 'polygon'
            ? <FormField label={t('Exterior ring (counter-clockwise, closed)', '外周リング (反時計回り、閉じたもの)')}><Input value={fenceForm.ring} disabled={busy} placeholder="[[139.7,35.6],[139.8,35.6],[139.8,35.7],[139.7,35.6]]" onChange={({detail}) => setFenceForm(f => ({...f, ring: detail.value}))}/></FormField>
            : <SpaceBetween direction="horizontal" size="s">
              <FormField label={t('Center longitude', '中心の経度')}><Input value={fenceForm.lon} disabled={busy} onChange={({detail}) => setFenceForm(f => ({...f, lon: detail.value}))}/></FormField>
              <FormField label={t('Center latitude', '中心の緯度')}><Input value={fenceForm.lat} disabled={busy} onChange={({detail}) => setFenceForm(f => ({...f, lat: detail.value}))}/></FormField>
              <FormField label={t('Radius (m)', '半径 (m)')}><Input value={fenceForm.radius} disabled={busy} onChange={({detail}) => setFenceForm(f => ({...f, radius: detail.value}))}/></FormField>
            </SpaceBetween>}
          <Button variant="primary" disabled={busy || !canWrite(fences) || !fenceForm.id.trim()} onClick={putFence}>{t('Save geofence', 'ジオフェンスを保存')}</Button>
          {fenceNotice && <Alert type={fenceNotice.type}>{fenceNotice.message}</Alert>}
        </>}
      </SpaceBetween>
      <SpaceBetween size="s">
        <FormField label={t('Tracker', 'トラッカー')} errorText={positions.error}>
          <Select selectedOption={trackerOptions.find(o => o.value === tracker) || null} disabled={busy || !trackerOptions.length} options={trackerOptions}
            placeholder={trackerOptions.length ? t('Choose a tracker', 'トラッカーを選択') : t('No trackers in this Region', 'このリージョンにトラッカーはありません')}
            onChange={({detail}) => chooseTracker(detail.selectedOption.value)}/>
        </FormField>
        {tracker && <>
          <Table items={positions.items} trackBy="key" variant="embedded" loading={positions.status === 'loading'} empty={<Box>{t('No device positions', 'デバイス位置はありません')}</Box>}
            header={<Header variant="h3" counter={'(' + positions.items.length + ')'}>{t('Latest device positions', '最新のデバイス位置')}</Header>}
            columnDefinitions={[{id: 'device', header: t('Device ID', 'デバイス ID'), cell: r => r.device, minWidth: 140},
              {id: 'position', header: t('Longitude, latitude', '経度, 緯度'), cell: r => r.position, minWidth: 180},
              {id: 'accuracy', header: t('Accuracy', '精度'), cell: r => r.accuracy, minWidth: 100},
              {id: 'sample', header: t('Sample time', 'サンプル時刻'), cell: r => r.sample, minWidth: 200}]}/>
          <SpaceBetween direction="horizontal" size="s">
            <FormField label={t('Device ID', 'デバイス ID')}><Input value={positionForm.device} disabled={busy} onChange={({detail}) => setPositionForm(f => ({...f, device: detail.value}))}/></FormField>
            <FormField label={t('Longitude', '経度')}><Input value={positionForm.lon} disabled={busy} onChange={({detail}) => setPositionForm(f => ({...f, lon: detail.value}))}/></FormField>
            <FormField label={t('Latitude', '緯度')}><Input value={positionForm.lat} disabled={busy} onChange={({detail}) => setPositionForm(f => ({...f, lat: detail.value}))}/></FormField>
          </SpaceBetween>
          <Button variant="primary" disabled={busy || !canWrite(positions)} onClick={sendPosition}>{t('Send position', '位置を送信')}</Button>
          {consumers.error && <Alert type="error">{consumers.error}</Alert>}
          <Table items={consumers.items} trackBy="key" variant="embedded" empty={<Box>{t('No linked collections', '関連付けられたコレクションはありません')}</Box>}
            header={<Header variant="h3" counter={'(' + consumers.items.length + ')'}>{t('Linked geofence collections', '関連付けられたジオフェンスコレクション')}</Header>}
            columnDefinitions={[{id: 'arn', header: 'ARN', cell: r => r.arn, minWidth: 260},
              {id: 'actions', header: t('Actions', '操作'), cell: r => <Button variant="inline-link" disabled={busy || !canWrite(consumers)} onClick={() => unlinkCollection(r.arn)}>{t('Unlink', '解除')}</Button>, minWidth: 100}]}/>
          <SpaceBetween direction="horizontal" size="s">
            <Select selectedOption={linkChoice && linkable.includes(linkChoice.value) ? linkChoice : null} disabled={busy || !linkable.length}
              options={linkable.map(name => ({value: name, label: name}))} placeholder={t('Collection to link', '関連付けるコレクション')}
              onChange={({detail}) => setLinkChoice(detail.selectedOption)}/>
            <Button disabled={busy || !canWrite(consumers) || !linkChoice || !linkable.includes(linkChoice.value)} onClick={() => linkCollection(linkChoice.value)}>{t('Link collection', 'コレクションを関連付け')}</Button>
          </SpaceBetween>
          {trackerNotice && <Alert type={trackerNotice.type}>{trackerNotice.message}</Alert>}
        </>}
      </SpaceBetween>
      <SpaceBetween size="s">
        <Header variant="h3" description={t('Places come from the operator of this simulator, not from Esri, HERE or Grab.', '場所はこのシミュレーターの運用者が登録したもので、Esri、HERE、Grab のデータではありません。')}>{t('Place search', '場所の検索')}</Header>
        <FormField label={t('Place index', 'プレイスインデックス')}>
          <Select selectedOption={indexOptions.find(o => o.value === places.name) || null} disabled={busy || !indexOptions.length} options={indexOptions}
            placeholder={indexOptions.length ? t('Choose a place index', 'プレイスインデックスを選択') : t('No place indexes in this Region', 'このリージョンにプレイスインデックスはありません')}
            onChange={({detail}) => setPlaces({...selectResource(detail.selectedOption.value), status: 'none'})}/>
        </FormField>
        {places.name && <FormField label={t('Text', '検索する文字')}><Input value={placeText} disabled={busy} onChange={({detail}) => setPlaceText(detail.value)}/></FormField>}
        {places.name && <Button disabled={busy || !placeText.trim()} onClick={searchPlaces}>{t('Search places', '場所を検索')}</Button>}
        {places.error && <Alert type="error">{places.error}</Alert>}
        {(places.status === 'loading' || places.status === 'loaded') && <Table items={places.items} trackBy="key" variant="embedded" loading={places.status === 'loading'}
          empty={<Box>{t('No place of the operator matches', '一致する場所は運用者の登録にありません')}</Box>}
          columnDefinitions={[{id: 'label', header: t('Label', 'ラベル'), cell: r => r.label, minWidth: 180, isRowHeader: true},
            {id: 'position', header: t('Longitude, latitude', '経度, 緯度'), cell: r => r.position, minWidth: 180},
            {id: 'relevance', header: t('Relevance', '関連度'), cell: r => r.relevance, minWidth: 100}]}/>}
      </SpaceBetween>
      {events.error && <Alert type="error">{events.error}</Alert>}
      <Table items={events.items} trackBy="key" variant="embedded" empty={<Box>{t('No events loaded', 'イベントは読み込まれていません')}</Box>}
        header={<Header variant="h3" counter={'(' + events.items.length + ')'} description={t('Newest first; the team operator can read the last 100.', '新しい順。チーム運用者は最新 100 件を読めます。')}
          actions={<Button disabled={busy} onClick={loadEvents}>{t('Load events', 'イベントを読み込む')}</Button>}>{t('Local events', 'ローカルイベント')}</Header>}
        columnDefinitions={[{id: 'time', header: t('Time', '時刻'), cell: r => r.time, minWidth: 180},
          {id: 'type', header: t('Event', 'イベント'), cell: r => r.type, minWidth: 90},
          {id: 'device', header: t('Device ID', 'デバイス ID'), cell: r => r.device, minWidth: 120},
          {id: 'geofence', header: t('Geofence ID', 'ジオフェンス ID'), cell: r => r.geofence, minWidth: 120},
          {id: 'position', header: t('Longitude, latitude', '経度, 緯度'), cell: r => r.position, minWidth: 180}]}/>
    </SpaceBetween>
  </Container>;
}
