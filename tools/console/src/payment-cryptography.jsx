import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {KEY_PRESETS, aliasNameValid, call, createKeyInput, keyActions, keyRow, loadPage, newPager} from './payment-cryptography.mjs';

// One list of the panel: its own rows, pager, error and request, so a
// failure in one list is never hidden by the other.
function useList(request, region, operation, member, onPending) {
  const [rows,setRows] = useState([]);
  const [pager,setPager] = useState(newPager());
  const [error,setError] = useState('');
  const [notice,setNotice] = useState('');
  const [busy,setBusy] = useState(false);
  const active = useRef(null);
  // The pager of the page shown now, for a reload started by an older click.
  const shown = useRef(pager);
  shown.current = pager;
  function begin() {
    // A replaced request never reaches end(), so it is not counted twice.
    const replaced = Boolean(active.current);
    if(replaced) active.current.abort();
    const controller = new AbortController();
    active.current=controller;setBusy(true);
    if(!replaced) onPending(true);
    return controller;
  }
  function end(controller) {if(active.current===controller){active.current=null;setBusy(false);onPending(false);}}
  async function load(index, from=pager, keepNotice=false) {
    const controller = begin();
    if(!keepNotice) setNotice('');
    try {
      const page = await loadPage(request, region, operation, member, from, index, controller.signal);
      if(active.current!==controller) return;
      setRows(page.rows);setPager(page.pager);setError('');
    } catch(failure) {
      if(active.current!==controller) return;
      setRows([]);setError(failure.message);
    } finally {end(controller);}
  }
  // A write reports its own failure and then reloads the current page.
  async function write(name, input, done) {
    const controller = begin();
    setNotice('');setError('');
    try {
      await call(request, region, name, input, controller.signal);
      if(active.current!==controller) return false;
      setNotice(done);
    } catch(failure) {
      if(active.current!==controller) return;
      setError(failure.message);end(controller);
      return false;
    }
    end(controller);
    await load(pager.index, pager, true);
    return true;
  }
  // reload reads again the page shown when it runs, not when it was asked for.
  const reload = () => load(shown.current.index, shown.current);
  useEffect(()=>{load(0,newPager());return ()=>{if(active.current){active.current.abort();active.current=null;onPending(false);}};},[]);
  return {rows,pager,error,notice,busy,load,reload,write};
}

function Paging({list,t}) {
  return <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={list.busy||list.pager.index===0} onClick={()=>list.load(list.pager.index-1)}>{t('Previous','前へ')}</Button>
    <Button disabled={list.busy||!list.pager.more} onClick={()=>list.load(list.pager.index+1)}>{t('Next','次へ')}</Button>
    <Button iconName="refresh" disabled={list.busy} onClick={()=>list.load(list.pager.index)}>{t('Refresh','更新')}</Button>
  </SpaceBetween>;
}

export default function PaymentCryptography({region,request,onPending}) {
  const {t} = useLocale();
  const pending = useRef(0);
  const track = value => {pending.current+=value?1:-1;onPending(pending.current>0);};
  const keys = useList(request, region, 'ListKeys', 'Keys', track);
  const aliases = useList(request, region, 'ListAliases', 'Aliases', track);
  const [preset,setPreset] = useState(KEY_PRESETS[0]);
  const [selected,setSelected] = useState('');
  const [aliasName,setAliasName] = useState('alias/');
  const rows = keys.rows.map(keyRow);
  // The actions always use the row as the list shows it now.
  const current = rows.find(row=>row.arn===selected);
  const labels = {StopKeyUsage:t('Stop key usage','キーの使用を停止'),StartKeyUsage:t('Start key usage','キーの使用を開始'),
    DeleteKey:t('Schedule deletion in 7 days','7 日後の削除を予約'),RestoreKey:t('Cancel deletion','削除を取り消す')};
  const option = p => ({value:p.id,label:t(p.en,p.ja)});
  // A key state change can change what the aliases report (an alias of a
  // deleted key is unassigned), so the alias page shown when the change
  // completes is read again.
  async function changeKey(action, input, done) {
    if(await keys.write(action, input, done)) await aliases.reload();
  }
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={t('(page ','(ページ ')+(keys.pager.index+1)+': '+rows.length+')'} actions={<Paging list={keys} t={t}/>}
      description={t('Keys are generated locally and stored in the simulator database. This is not a hardware security module and gives no PCI assurance.','キーはローカルで生成され、シミュレーターのデータベースに保存されます。ハードウェアセキュリティモジュールではなく、PCI の保証もありません。')}>{t('Keys','キー')}</Header>}>
      <SpaceBetween size="m">
        {keys.error&&<Alert type="error">{keys.error}</Alert>}
        {keys.notice&&<Alert type="success">{keys.notice}</Alert>}
        <SelectableTable label={t('Keys','キー')} rowName={row => row.id}
          variant="embedded" loading={keys.busy} loadingText={t('Loading keys','キーを読み込み中')} items={rows} trackBy="arn"
          selectedItems={current?[current]:[]} onSelectionChange={({detail})=>setSelected(detail.selectedItems[0]?.arn||'')}
          empty={t('No keys on this page','このページにキーはありません')} columnDefinitions={[
            {id:'id',header:t('Key ID','キー ID'),minWidth:180,cell:row=>row.id},
            {id:'usage',header:t('Key usage','キーの用途'),minWidth:280,cell:row=>row.usage},
            {id:'algorithm',header:t('Algorithm','アルゴリズム'),minWidth:140,cell:row=>row.algorithm},
            {id:'modes',header:t('Modes of use','使用モード'),minWidth:200,cell:row=>row.modes},
            {id:'state',header:t('State','状態'),minWidth:160,cell:row=>row.state},
            {id:'enabled',header:t('Enabled','有効'),minWidth:100,cell:row=>row.enabled?t('Yes','はい'):t('No','いいえ')},
            {id:'kcv',header:t('Key check value','キーチェック値'),minWidth:150,cell:row=>row.checkValue}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          {keyActions(current).map(action=><Button key={action} disabled={keys.busy} onClick={()=>changeKey(action,{KeyIdentifier:current.arn},labels[action]+': '+current.id)}>{labels[action]}</Button>)}
          {!current&&<span>{t('Select a key to change its state.','状態を変更するキーを選択してください。')}</span>}
        </SpaceBetween>
        <FormField label={t('New key','新しいキー')} description={t('Symmetric keys only. The key material never leaves the simulator.','対称キーのみです。キーマテリアルがシミュレーターの外に出ることはありません。')}
          secondaryControl={<Button variant="primary" disabled={keys.busy} onClick={()=>keys.write('CreateKey',createKeyInput(preset),t('Created a key','キーを作成しました'))}>{t('Create key','キーを作成')}</Button>}>
          <Select disabled={keys.busy} selectedOption={option(preset)} options={KEY_PRESETS.map(option)} onChange={({detail})=>setPreset(KEY_PRESETS.find(p=>p.id===detail.selectedOption.value))}/>
        </FormField>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" counter={t('(page ','(ページ ')+(aliases.pager.index+1)+': '+aliases.rows.length+')'} actions={<Paging list={aliases} t={t}/>}>{t('Aliases','エイリアス')}</Header>}>
      <SpaceBetween size="m">
        {aliases.error&&<Alert type="error">{aliases.error}</Alert>}
        {aliases.notice&&<Alert type="success">{aliases.notice}</Alert>}
        <Table variant="embedded" loading={aliases.busy} loadingText={t('Loading aliases','エイリアスを読み込み中')} items={aliases.rows} trackBy="AliasName"
          empty={t('No aliases on this page','このページにエイリアスはありません')} columnDefinitions={[
            {id:'name',header:t('Alias name','エイリアス名'),minWidth:220,cell:row=>row.AliasName},
            {id:'key',header:t('Key ARN','キー ARN'),minWidth:420,cell:row=>row.KeyArn||t('Not associated with a key','キーに関連付けられていません')},
            {id:'delete',header:t('Actions','アクション'),minWidth:140,cell:row=><Button variant="inline-link" disabled={aliases.busy}
              onClick={()=>aliases.write('DeleteAlias',{AliasName:row.AliasName},t('Deleted alias ','エイリアスを削除しました: ')+row.AliasName)}>{t('Delete','削除')}</Button>}]}/>
        <FormField label={t('New alias','新しいエイリアス')} description={current?t('The alias will name the selected key ','選択中のキーに関連付けます: ')+current.id:t('Without a selected key the alias names no key.','キーを選択しない場合、エイリアスはどのキーにも関連付けられません。')}
          errorText={aliasName!=='alias/'&&!aliasNameValid(aliasName)?t('Start with alias/ and use letters, digits, /, _ and -.','alias/ で始め、英数字、/、_、- を使用してください。'):undefined}
          secondaryControl={<Button disabled={aliases.busy||!aliasNameValid(aliasName)} onClick={()=>aliases.write('CreateAlias',{AliasName:aliasName,...(current&&{KeyArn:current.arn})},t('Created alias ','エイリアスを作成しました: ')+aliasName)}>{t('Create alias','エイリアスを作成')}</Button>}>
          <Input value={aliasName} disabled={aliases.busy} onChange={({detail})=>setAliasName(detail.value)}/>
        </FormField>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}

// The data plane has no console form: its operations take card and key data
// that the API reference and the SDKs send. The notice says so instead of
// showing an empty resource list.
export function PaymentCryptographyData() {
  const {t} = useLocale();
  return <Container header={<Header variant="h2">{t('Cryptographic requests','暗号リクエスト')}</Header>}>
    <SpaceBetween size="s">
      <span>{t('EncryptData, DecryptData, GenerateMac, VerifyMac, GenerateCardValidationData and VerifyCardValidationData are called with an SDK or from the API reference. They use the keys of AWS Payment Cryptography in the same Region.','EncryptData、DecryptData、GenerateMac、VerifyMac、GenerateCardValidationData、VerifyCardValidationData は SDK または API リファレンスから呼び出します。同じリージョンの AWS Payment Cryptography のキーを使用します。')}</span>
      <a href="/_simulator/docs/catalog.html?api=payment-cryptography-data" target="_blank" rel="noreferrer">{t('Open the API reference for these operations','これらの操作の API リファレンスを開く')}</a>
    </SpaceBetween>
  </Container>;
}
