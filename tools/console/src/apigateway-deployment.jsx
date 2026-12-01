import React, {useEffect,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {useLocale} from './i18n.jsx';
import {activeDeploymentPath,readActiveDeployment} from './apigateway-deployment.mjs';

export default function ActiveStageDeployment({region,apiId,stage,request}) {
  const {t}=useLocale();
  const path=activeDeploymentPath(region,apiId,stage);
  const [read,setRead]=useState(null);
  // Hide old results during the render that changes the selection or request
  // identity, without waiting for the old effect's abort cleanup.
  const visible=read?.stage===stage && read?.path===path && read?.region===region && read?.request===request ? read : null;
  useEffect(()=>{
    if (!path) return;
    const pending=new AbortController();
    const scope={stage,path,region,request};
    setRead(null);
    readActiveDeployment(request,{region,apiId,stage},pending.signal)
      .then(result=>{if(!pending.signal.aborted)setRead({...scope,result});})
      .catch(()=>{if(!pending.signal.aborted)setRead(scope);});
    return ()=>pending.abort();
  },[region,apiId,stage,path,request]);

  return <SpaceBetween size="xs">
    <Header variant="h3">{t('Active deployment','現在のデプロイメント')}</Header>
    {!path || (visible&&!visible.result)
      ? <Alert type="warning" header={t('Deployment details unavailable.','デプロイメントの詳細を表示できません。')}>
          {t('Open the stage again to retry.','再試行するにはステージを開き直してください。')}
        </Alert>
      : visible
        ? <KeyValuePairs columns={1} items={[
           {label:t('Deployment description','デプロイメントの説明'),value:visible.result.description
             ? <span style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere'}}>{visible.result.description}</span>
             : t('No description','説明なし')},
           {label:t('Deployment created (UTC)','デプロイメントの作成日時 (UTC)'),
             value:<time dateTime={visible.result.createdAt}>{visible.result.createdAt}</time>},
         ]}/>
        : <div role="status"><Box>{t('Loading deployment details…','デプロイメントの詳細を読み込み中…')}</Box></div>}
  </SpaceBetween>;
}
