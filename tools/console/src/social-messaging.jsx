import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {SIGNING_NAME, accountRows, collectPages, detailPath, errorMessage, keptSelection, latestOnly, listPath, parseBody, phoneRows} from './social-messaging.mjs';

// Linked WhatsApp Business Accounts and their phone numbers. Read-only: links
// are made through the local signup fixture with the SDK.
export default function SocialMessaging({region, request}) {
  const {t} = useLocale();
  const [accounts, setAccounts] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [listError, setListError] = useState('');
  const [listLoading, setListLoading] = useState(false);
  const [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [detailLoading, setDetailLoading] = useState(false);
  const list = useRef(latestOnly());
  const details = useRef(latestOnly());
  const current = useRef('');
  const get = useCallback(async (path, signal) => {
    const response = await request(path, {method: 'GET', signal, redirect: 'error',
      headers: {'X-Simulator-Service': SIGNING_NAME, 'X-Simulator-Region': region}});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorMessage(body, response.status));
    return body;
  }, [region, request]);
  const select = useCallback(async id => {
    current.current = id;
    setSelected(id); setDetail(null); setDetailError('');
    if (!id) {details.current.cancel(); setDetailLoading(false); return;}
    const ticket = details.current.begin();
    setDetailLoading(true);
    try {
      const body = await get(detailPath(id), ticket.signal);
      if (details.current.isCurrent(ticket)) setDetail(body.account || null);
    } catch (error) {
      if (details.current.isCurrent(ticket)) setDetailError(error.message);
    } finally {
      if (details.current.isCurrent(ticket)) setDetailLoading(false);
    }
  }, [get]);
  const loadList = useCallback(async () => {
    const ticket = list.current.begin();
    setListLoading(true); setListError('');
    try {
      const page = await collectPages(token => get(listPath(token), ticket.signal));
      if (!list.current.isCurrent(ticket)) return;
      const rows = accountRows(page.items);
      setAccounts(rows); setTruncated(page.truncated);
      // Reload the selected account's numbers, or clear them if it was disassociated.
      if (current.current) select(keptSelection(rows, current.current));
    } catch (error) {
      if (list.current.isCurrent(ticket)) setListError(error.message);
    } finally {
      if (list.current.isCurrent(ticket)) setListLoading(false);
    }
  }, [get, select]);
  useEffect(() => {
    loadList();
    return () => {list.current.cancel(); details.current.cancel();};
  }, [loadList]);
  const phones = phoneRows(detail);
  return <SpaceBetween size="m">
    <Alert type="info">{t('The simulator never contacts Meta. Link a WhatsApp Business Account with the SDK and the local signup fixture token tcsim-local-whatsapp-signup-NN. Text messages stay in the local sink, which the team operator reads. Media and templates are not available.',
      'シミュレーターは Meta に接続しません。WhatsApp Business Account は SDK とローカルのサインアップ用フィクスチャトークン tcsim-local-whatsapp-signup-NN で連携します。テキストメッセージはローカルの記録先に保存され、チームの管理者が読み取れます。メディアとテンプレートは利用できません。')}</Alert>
    <Container header={<Header variant="h2" counter={'(' + accounts.length + ')'}
      actions={<Button iconName="refresh" disabled={listLoading} onClick={loadList}>{t('Refresh', '更新')}</Button>}>{t('Linked WhatsApp Business Accounts', '連携済み WhatsApp Business Account')}</Header>}>
      <SpaceBetween size="s">
        {listError && <Alert type="error">{listError}</Alert>}
        {truncated && <Alert type="warning">{t('Only the first 50 pages are shown.', '最初の 50 ページのみ表示しています。')}</Alert>}
        <SelectableTable label={t('Linked WhatsApp Business Accounts', '連携済み WhatsApp Business Account')} rowName={a => a.id}
          variant="embedded" items={accounts} trackBy="id" loading={listLoading} loadingText={t('Loading', '読み込み中')}
          selectedItems={accounts.filter(a => a.id === selected)}
          onSelectionChange={({detail: change}) => select(change.selectedItems[0]?.id || '')}
          empty={<Box textAlign="center">{t('No linked accounts in this Region', 'このリージョンに連携済みアカウントはありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: 'ID', cell: a => a.id, minWidth: 200},
            {id: 'status', header: t('Registration', '登録状態'), cell: a => a.status, minWidth: 120},
            {id: 'linked', header: t('Linked', '連携日時'), cell: a => a.linked, minWidth: 200},
            {id: 'destination', header: t('Event destination', 'イベント送信先'), cell: a => a.destination || '-', minWidth: 200}]}/>
      </SpaceBetween>
    </Container>
    {selected && <Container header={<Header variant="h2" counter={'(' + phones.length + ')'}>{t('Phone numbers', '電話番号')}</Header>}>
      <SpaceBetween size="s">
        {detailError && <Alert type="error">{detailError}</Alert>}
        <Table variant="embedded" items={phones} trackBy="id" loading={detailLoading} loadingText={t('Loading', '読み込み中')}
          empty={<Box textAlign="center">{t('No phone numbers', '電話番号がありません')}</Box>}
          columnDefinitions={[
            {id: 'number', header: t('Phone number', '電話番号'), cell: p => p.number, minWidth: 140},
            {id: 'id', header: 'ID', cell: p => p.id, minWidth: 220},
            {id: 'localization', header: t('Data localization', 'データ保存先'), cell: p => p.localization || '-', minWidth: 120},
            {id: 'meta', header: t('Local Meta ID', 'ローカル Meta ID'), cell: p => p.metaId, minWidth: 180}]}/>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
