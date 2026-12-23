import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {datastoreOptions, imageSetRows, pages, readAnswer} from './medicalimaging-imagesets.mjs';

// One request at a time: every action reloads what it shows, and the controls
// stay disabled while a request is in flight, so rows of one data store are
// never shown or deleted under another.
export default function MedicalImagingImageSets({region, request, onPending}) {
  const {t} = useLocale();
  const [stores, setStores] = useState([]);
  const [store, setStore] = useState(null);
  const [rows, setRows] = useState(null);
  const [selected, setSelected] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  async function call(method, path, body, controller) {
    const response = await request(path, {method, signal: controller.signal, redirect: 'error',
      headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'medical-imaging', 'X-Simulator-Region': region},
      body: body === undefined ? undefined : JSON.stringify(body)});
    return readAnswer(response);
  }
  async function run(work, success) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {
      await work(controller);
      if (active.current !== controller) return;
      if (success) setFeedback({type: 'success', message: success});
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  const loadStores = controller => pages(token => call('GET', '/datastore?maxResults=50' + (token ? '&nextToken=' + encodeURIComponent(token) : ''), undefined, controller),
    output => datastoreOptions(output, region)).then(options => {
    if (active.current !== controller) return;
    setStores(options);
    setStore(current => options.find(option => option.value === current?.value) || null);
  });
  const loadSets = (controller, id) => pages(token => call('POST', '/datastore/' + encodeURIComponent(id) + '/searchImageSets?maxResults=50' +
    (token ? '&nextToken=' + encodeURIComponent(token) : ''), {}, controller), imageSetRows).then(loaded => {
    if (active.current !== controller) return;
    setRows(loaded); setSelected([]);
  });
  useEffect(() => {run(loadStores);}, []);
  const row = selected[0];
  return <Container header={<Header variant="h2" description={t('Image sets created by DICOM import jobs. Only metadata is kept: no pixel data or image frames are stored.', 'DICOM インポートジョブで作成されたイメージセットです。メタデータのみを保持し、ピクセルデータや画像フレームは保存しません。')}>{t('Image sets', 'イメージセット')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Data store', 'データストア')}>
          <Select selectedOption={store} options={stores} disabled={busy || !stores.length} ariaLabel={t('Data store', 'データストア')}
            placeholder={t('No data stores', 'データストアなし')}
            onChange={({detail}) => {setStore(detail.selectedOption); setRows(null); setSelected([]);}}/>
        </FormField>
        <Button disabled={busy} onClick={() => run(loadStores)}>{t('Refresh data stores', 'データストアを再読み込み')}</Button>
        <Button variant="primary" disabled={busy || !store} onClick={() => run(controller => loadSets(controller, store.value))}>{t('Load image sets', 'イメージセットを読み込む')}</Button>
      </SpaceBetween>
      {rows && <SelectableTable label={t('Image sets', 'イメージセット')} rowName={r => r.id} variant="embedded" items={rows} trackBy="key" selectedItems={selected}
        onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
        empty={<Box textAlign="center">{t('No image sets', 'イメージセットなし')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Image set', 'イメージセット'), cell: r => r.id, minWidth: 280},
          {id: 'patient', header: t('Patient ID', '患者 ID'), cell: r => r.patient || '-', minWidth: 120},
          {id: 'study', header: t('Study UID', 'スタディ UID'), cell: r => r.study || '-', minWidth: 200},
          {id: 'series', header: t('Series UID', 'シリーズ UID'), cell: r => r.series || '-', minWidth: 200},
          {id: 'modality', header: t('Modality', 'モダリティ'), cell: r => r.modality || '-', minWidth: 100},
          {id: 'version', header: t('Version', 'バージョン'), cell: r => r.version ?? '-', minWidth: 90},
          {id: 'primary', header: t('Primary', 'プライマリ'), cell: r => r.primary ? t('Yes', 'はい') : t('No', 'いいえ'), minWidth: 90},
        ]}/>}
      {rows && <Button disabled={busy || !row || !store} onClick={() => run(async controller => {
        const id = store.value;
        await call('POST', '/datastore/' + encodeURIComponent(id) + '/imageSet/' + encodeURIComponent(row.id) + '/deleteImageSet', undefined, controller);
        await loadSets(controller, id);
      }, t('Image set deleted', 'イメージセットを削除しました'))}>{t('Delete image set', 'イメージセットを削除')}</Button>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
