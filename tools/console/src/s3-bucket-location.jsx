import React, {useEffect,useMemo,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {bucketLocationPath,savedBucketRegion} from './s3-bucket-location.mjs';

export default function S3BucketLocation({bucket,request}) {
  const {t}=useLocale();
  const path=bucketLocationPath(bucket);
  const scope=useMemo(()=>path ? {} : null,[path,request]);
  const [observed,setObserved]=useState(null);
  const current=scope && observed?.scope===scope ? observed : null;
  useEffect(()=>{
    setObserved(null);
    if(!scope)return;
    const controller=new AbortController();
    const {signal}=controller;
    (async()=>{
      let region=null;
      try {
        const reply=await request(path,{method:'GET',redirect:'error',signal});
        if(reply.status===200){
          const body=await reply.text();
          if(body.length<=4096 && !/<!(?:DOCTYPE|ENTITY)\b/i.test(body)){
            region=savedBucketRegion(new DOMParser().parseFromString(body,'application/xml'));
          }
        }
      } catch { /* A refused native read never supplies a region. */ }
      if(!signal.aborted)setObserved({scope,region});
    })();
    return ()=>controller.abort();
  },[scope,path,request]);
  const title=t('Bucket location','バケットの場所');
  return <section aria-label={title}>
    <Container header={<Header variant="h2">{title}</Header>}>
      {current?.region ? <KeyValuePairs columns={1} items={[{label:t('AWS Region','AWS リージョン'),value:current.region}]}/>
        : scope && !current ? <StatusIndicator type="loading">{t('Reading bucket location','バケットの場所を読み込み中')}</StatusIndicator>
        : <Alert type="error">{t('Bucket location could not be read.','バケットの場所を読み取れませんでした。')}</Alert>}
    </Container>
  </section>;
}
