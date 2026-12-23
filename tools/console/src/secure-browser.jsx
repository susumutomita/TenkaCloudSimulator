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
import {sbAssociate, sbDisassociate, sbKinds, sbLoad, sbShort} from './secure-browser.mjs';

// Portals with their user settings and network settings. Every change is
// followed by a reread, so the table shows only what the API returned.
export default function SecureBrowser({region, request, onPending}) {
  const {t} = useLocale();
  const [data, setData] = useState(null);
  const [portal, setPortal] = useState('');
  const [choice, setChoice] = useState({userSettings: '', networkSettings: ''});
  // loadErrors belong to the last reread; actionError belongs to the last
  // Associate or Disassociate and is cleared only when the next one starts,
  // so the reread that follows a refusal never hides it.
  const [loadErrors, setLoadErrors] = useState({});
  const [actionError, setActionError] = useState('');
  const [done, setDone] = useState('');
  const [working, setWorking] = useState(false);
  const active = useRef(null);
  const label = {userSettings: t('User settings', 'ユーザー設定'), networkSettings: t('Network settings', 'ネットワーク設定')};
  function load() {
    active.current?.abort();
    const controller = new AbortController(); active.current = controller;
    sbLoad(request, region, controller.signal)
      .then(next => {if (!controller.signal.aborted) {setData(next); setLoadErrors(next.errors);}})
      .catch(e => {if (!controller.signal.aborted) {setData({portals: [], userSettings: [], networkSettings: []}); setLoadErrors({portals: e.message});}});
  }
  useEffect(() => {load(); return () => active.current?.abort();}, [region]);
  const selected = data?.portals.find(p => p.arn === portal);
  async function change(kind, associate) {
    if (working || !selected) return;
    setWorking(true); onPending?.(true); setActionError(''); setDone('');
    try {
      if (associate) await sbAssociate(request, region, selected.arn, kind, choice[kind]);
      else await sbDisassociate(request, region, selected.arn, kind);
      setDone(associate ? t('Associated.', '関連付けました。') : t('Disassociated.', '関連付けを解除しました。'));
    } catch (e) {setActionError(e.message);}
    setWorking(false); onPending?.(false);
    load();
  }
  return <Container header={<Header variant="h2" description={t(
    'A portal holds one user settings and one network settings resource; one settings resource can serve several portals. No browser session runs, so settings are stored but never applied.',
    'ポータルはユーザー設定とネットワーク設定を 1 つずつ持ち、1 つの設定を複数のポータルで共有できます。ブラウザーセッションは実行されないため、設定は保存されますが適用されません。')}>
    {t('Portal settings', 'ポータルの設定')}</Header>}>
    <SpaceBetween size="m">
      {['portals', 'userSettings', 'networkSettings'].filter(kind => loadErrors[kind]).map(kind => <Alert key={kind} type="error"
        header={{portals: t('Portals could not be listed', 'ポータルを一覧できません'), userSettings: t('User settings could not be listed', 'ユーザー設定を一覧できません'), networkSettings: t('Network settings could not be listed', 'ネットワーク設定を一覧できません')}[kind]}>{loadErrors[kind]}</Alert>)}
      {actionError && <Alert type="error">{actionError}</Alert>}
      {done && <Alert type="success">{done}</Alert>}
      <SelectableTable label={t('Portals', 'ポータル')} rowName={p => p.name + ' ' + sbShort(p.arn)}
        loading={data === null} loadingText={t('Loading portals', 'ポータルを読み込み中')} items={data?.portals || []} trackBy="arn" variant="embedded"
        selectedItems={selected ? [selected] : []} onSelectionChange={({detail}) => {setPortal(detail.selectedItems[0]?.arn || ''); setDone('');}}
        empty={<Box textAlign="center" color="inherit">{t('No portals in this Region.', 'このリージョンにポータルはありません。')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Display name', '表示名'), cell: p => p.name},
          {id: 'id', header: t('Portal ID', 'ポータル ID'), cell: p => sbShort(p.arn)},
          {id: 'status', header: t('Status', 'ステータス'), cell: p => p.status},
          {id: 'user', header: label.userSettings, cell: p => sbShort(p.userSettings)},
          {id: 'network', header: label.networkSettings, cell: p => sbShort(p.networkSettings)}]}/>
      {selected && sbKinds.map(kind => <FormField key={kind} label={label[kind]}
        description={selected[kind] ? t('Associated: ', '関連付け済み: ') + sbShort(selected[kind]) : t('None associated.', '関連付けなし。')}>
        <SpaceBetween direction="horizontal" size="xs">
          <Select selectedOption={choice[kind] ? {value: choice[kind], label: sbShort(choice[kind])} : null}
            placeholder={t('Choose settings', '設定を選択')} disabled={Boolean(selected[kind])}
            options={(data?.[kind] || []).map(arn => ({value: arn, label: sbShort(arn)}))}
            onChange={({detail}) => setChoice({...choice, [kind]: detail.selectedOption.value})}/>
          <Button loading={working} disabled={Boolean(selected[kind]) || !choice[kind]} onClick={() => change(kind, true)}>{t('Associate', '関連付け')}</Button>
          <Button loading={working} disabled={!selected[kind]} onClick={() => change(kind, false)}>{t('Disassociate', '関連付けを解除')}</Button>
        </SpaceBetween>
      </FormField>)}
    </SpaceBetween>
  </Container>;
}
