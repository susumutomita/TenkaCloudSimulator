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
import {useLocale} from './i18n.jsx';
import {OutpostsInventoryView, validOutpostId} from './outposts-assets.mjs';

export default function OutpostsAssets({region,request,onPending}) {
  const {t} = useLocale();
  const [outpost,setOutpost] = useState('');
  const [state,setState] = useState(null);
  const view = useRef(null);
  useEffect(()=>{
    const current = new OutpostsInventoryView(request,region,next=>{setState(next);onPending(next.loading);});
    view.current = current;
    setState(current.state);
    return ()=>{current.dispose();onPending(false);};
  },[region]);
  const s = state||{};
  const empty = text=><Box textAlign="center" color="inherit">{text}</Box>;
  return <Container header={<Header variant="h2" description={t('The simulator installs no hardware, so a stored Outpost lists no assets and no asset instances.','シミュレーターはハードウェアを設置しないため、保存された Outpost のアセットとアセットインスタンスは常に空です。')}>{t('Outpost inventory','Outpost のインベントリ')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Outpost ID or ARN','Outpost ID または ARN')} errorText={outpost&&!validOutpostId(outpost)?t('Use an op- identifier or an Outpost ARN.','op- で始まる ID または Outpost の ARN を指定してください。'):undefined}>
        <Input value={outpost} disabled={s.loading} onChange={({detail})=>setOutpost(detail.value)}/></FormField>
      <Button disabled={s.loading||!validOutpostId(outpost)} loading={s.loading} onClick={()=>view.current?.load(outpost)}>{t('List assets and asset instances','アセットとアセットインスタンスを一覧表示')}</Button>
      {s.AssetsError&&<Alert type="error" header="ListAssets">{s.AssetsError}</Alert>}
      {s.Assets&&<Table variant="embedded" header={<Header counter={'('+s.Assets.length+')'}>{t('Assets','アセット')}</Header>} items={s.Assets}
        empty={empty(t('No assets are installed on this Outpost.','この Outpost にはアセットが設置されていません。'))}
        columnDefinitions={[{id:'id',header:t('Asset ID','アセット ID'),cell:a=>a.AssetId||'-',minWidth:140},{id:'rack',header:t('Rack ID','ラック ID'),cell:a=>a.RackId||'-',minWidth:120},
          {id:'type',header:t('Type','種類'),cell:a=>a.AssetType||'-',minWidth:100},{id:'state',header:t('State','状態'),cell:a=>a.ComputeAttributes?.State||'-',minWidth:100}]}/>}
      {s.AssetInstancesError&&<Alert type="error" header="ListAssetInstances">{s.AssetInstancesError}</Alert>}
      {s.AssetInstances&&<Table variant="embedded" header={<Header counter={'('+s.AssetInstances.length+')'}>{t('Asset instances','アセットインスタンス')}</Header>} items={s.AssetInstances}
        empty={empty(t('No instances run on this Outpost.','この Outpost で実行中のインスタンスはありません。'))}
        columnDefinitions={[{id:'id',header:t('Instance ID','インスタンス ID'),cell:i=>i.InstanceId||'-',minWidth:140},{id:'type',header:t('Instance type','インスタンスタイプ'),cell:i=>i.InstanceType||'-',minWidth:120},
          {id:'asset',header:t('Asset ID','アセット ID'),cell:i=>i.AssetId||'-',minWidth:120},{id:'account',header:t('Account','アカウント'),cell:i=>i.AccountId||'-',minWidth:120}]}/>}
    </SpaceBetween>
  </Container>;
}
