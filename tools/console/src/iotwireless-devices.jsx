import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {deviceStatistics, listDevicesPage, nextPages, testDevice} from './iotwireless-devices.mjs';

// Wireless devices from ListWirelessDevices, and for the selected device its
// statistics and TestWirelessDevice. The simulator routes the documented
// Hello uplink to the device's destination only; no IoT rule runs.
export default function WirelessDevices({request, region, t}) {
  const [pages, setPages] = useState(['']);
  const [index, setIndex] = useState(0);
  const [rows, setRows] = useState([]);
  const [loading, setLoading] = useState(true);
  const [listError, setListError] = useState('');
  const [revision, setRevision] = useState(0);
  const [selected, setSelected] = useState(null);
  const [stats, setStats] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [result, setResult] = useState('');
  const [testing, setTesting] = useState(false);
  const current = useRef(null);
  const detail = useRef(null);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setListError('');
    listDevicesPage(request, region, pages[index], controller.signal)
      .then(page => {
        if (controller.signal.aborted) return;
        setRows(page.rows);
        setPages(value => nextPages(value, index, page.next));
      })
      .catch(e => {if (!controller.signal.aborted) {setRows([]); setListError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, index, revision]);

  // Selecting another device drops the previous device's detail and aborts
  // its pending read; a late answer for another device is never shown.
  const select = device => {
    detail.current?.abort();
    current.current = device?.id ?? null;
    setSelected(device); setStats(null); setResult(''); setDetailError('');
    if (!device) return;
    const controller = new AbortController();
    detail.current = controller;
    deviceStatistics(request, region, device.id, controller.signal)
      .then(next => {if (!controller.signal.aborted && current.current === next.id) setStats(next);})
      .catch(e => {if (!controller.signal.aborted && current.current === device.id) setDetailError(e.message);});
  };
  useEffect(() => () => detail.current?.abort(), []);

  const runTest = () => {
    const id = selected?.id;
    if (!id || testing) return;
    setTesting(true); setDetailError(''); setResult('');
    testDevice(request, region, id)
      .then(text => {
        if (current.current !== id) return null;
        setResult(text);
        return deviceStatistics(request, region, id).then(next => {if (current.current === next.id) setStats(next);});
      })
      .catch(e => {if (current.current === id) setDetailError(e.message);})
      .finally(() => setTesting(false));
  };

  return <SpaceBetween size="m">
    {listError && <Alert type="error">{listError}</Alert>}
    <SelectableTable label={t('Wireless devices', 'ワイヤレスデバイス')} rowName={item => item.id}
      items={rows} trackBy="id" wrapLines loading={loading} loadingText={t('Loading wireless devices', 'ワイヤレスデバイスを読み込み中')}
      selectedItems={selected ? rows.filter(r => r.id === selected.id) : []}
      onSelectionChange={e => {if (!testing) select(e.detail.selectedItems[0] ?? null);}}
      ariaLabels={{tableLabel: t('Wireless devices', 'ワイヤレスデバイス')}}
      empty={<Box textAlign="center" color="inherit">{t('No wireless devices in this Region.', 'このリージョンにワイヤレスデバイスはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + rows.length + (pages[index + 1] ? '+' : '') + ')'}
        description={<span className="catalog-key">ListWirelessDevices</span>}
        actions={<Button iconName="refresh" disabled={loading || testing} ariaLabel={t('Refresh wireless devices', 'ワイヤレスデバイスを更新')}
          onClick={() => {select(null); setRevision(value => value + 1);}}/>}>{t('Wireless devices', 'ワイヤレスデバイス')}</Header>}
      pagination={<Pagination currentPageIndex={index + 1} pagesCount={pages.length} openEnd={false} disabled={loading || testing}
        onChange={e => {select(null); setIndex(e.detail.currentPageIndex - 1);}}/>}
      columnDefinitions={[
        {id: 'id', header: t('Device ID', 'デバイス ID'), minWidth: 280, cell: d => <span className="catalog-key">{d.id}</span>, isRowHeader: true},
        {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: d => d.name},
        {id: 'type', header: t('Type', 'タイプ'), minWidth: 100, cell: d => d.type},
        {id: 'devEui', header: 'DevEUI', minWidth: 170, cell: d => <span className="catalog-key">{d.devEui}</span>},
        {id: 'destination', header: t('Destination', '送信先'), minWidth: 140, cell: d => d.destination},
        {id: 'lastUplink', header: t('Last uplink', '最終アップリンク'), minWidth: 200, cell: d => d.lastUplink || '-'},
      ]}/>
    {selected && <Container header={<Header variant="h3"
      description={t('Sends the documented Hello uplink to the device destination. The simulator has no AWS IoT rules engine and publishes no uplink to an MQTT topic, so no rule action runs.',
        '公式に定義された Hello アップリンクをデバイスの送信先へ送ります。シミュレーターには AWS IoT ルールエンジンがなく、アップリンクを MQTT トピックにも発行しないため、ルールアクションは実行されません。')}
      actions={<Button loading={testing} disabled={testing} onClick={runTest}>{t('Send test uplink', 'テストアップリンクを送信')}</Button>}>
      <span className="catalog-key">{selected.id}</span></Header>}>
      <SpaceBetween size="s">
        {detailError && <Alert type="error">{detailError}</Alert>}
        {result && <Alert type="success">{result}</Alert>}
        <KeyValuePairs columns={2} items={[
          {label: t('Destination', '送信先'), value: selected.destination || '-'},
          {label: t('Last uplink received', '最終アップリンク受信'), value: stats ? stats.lastUplink || t('None', 'なし') : '-'},
        ]}/>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
