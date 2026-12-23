import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {listEnvironments, readAnswer} from './thinclient-environments.mjs';

// Serialize loads and deletions so a late list cannot restore a deleted row.
export default function ThinClientEnvironments({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState(null);
  const [selected, setSelected] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  async function call(method, path, controller) {
    const response = await request(path, {method, signal: controller.signal, redirect: 'error',
      headers: {'X-Simulator-Service': 'thinclient', 'X-Simulator-Region': region}});
    return readAnswer(response);
  }
  async function run(target) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {
      if (target) {
        await call('DELETE', '/environments/' + encodeURIComponent(target.id) + '?clientToken=' + encodeURIComponent(crypto.randomUUID()), controller);
        if (active.current !== controller) return;
        // The legacy Region refuses a fresh list after its last deletion.
        setRows(previous => previous.filter(item => item.key !== target.key));
        setFeedback({type: 'success', message: t('Environment deleted', '環境を削除しました')});
      } else {
        const loaded = await listEnvironments(path => call('GET', path, controller), region);
        if (active.current !== controller) return;
        setRows(loaded);
      }
      setSelected([]);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  const row = selected[0];
  return <Container header={<Header variant="h2" description={t('Environments and their activation codes. The simulator has no WorkSpaces Thin Client hardware: only its operator registers a synthetic device with an activation code. An environment that still has devices cannot be deleted.', '環境とそのアクティベーションコードです。シミュレーターに WorkSpaces Thin Client の実機はありません。アクティベーションコードで合成デバイスを登録できるのは、シミュレーターの運営者だけです。デバイスが残っている環境は削除できません。')}>{t('Thin Client environments', 'Thin Client 環境')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={busy} onClick={() => run()}>{t('Load environments', '環境を読み込む')}</Button>
        <Button disabled={busy || !row} onClick={() => run(row)}>{t('Delete environment', '環境を削除')}</Button>
      </SpaceBetween>
      {rows && <SelectableTable label={t('Thin Client environments', 'Thin Client 環境')} rowName={r => r.name + ' ' + r.id}
        variant="embedded" items={rows} trackBy="key" selectedItems={selected}
        onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
        empty={<Box textAlign="center">{t('No environments', '環境なし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: r => r.name || '-', minWidth: 160},
          {id: 'id', header: t('ID', 'ID'), cell: r => r.id, minWidth: 120},
          {id: 'desktop', header: t('Desktop type', 'デスクトップの種類'), cell: r => r.desktopType || '-', minWidth: 140},
          {id: 'code', header: t('Activation code', 'アクティベーションコード'), cell: r => r.code || '-', minWidth: 150},
          {id: 'updates', header: t('Software updates', 'ソフトウェア更新'), cell: r => r.updateMode || '-', minWidth: 140},
          {id: 'created', header: t('Created', '作成日時'), cell: r => r.created || '-', minWidth: 200},
        ]}/>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
