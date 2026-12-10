import React,{useLayoutEffect,useRef,useState} from 'react';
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
import {countLabel,searchInput,searchPage} from './resource-explorer-search.mjs';

// Runs the real Search operation of the selected Region against the same API the SDK uses.
export default function ResourceSearch({request,region}) {
  const {t}=useLocale(),active=useRef(null);
  const [query,setQuery]=useState(''),[view,setView]=useState('');
  const [state,setState]=useState({busy:false,error:'',page:null,tokens:[],index:0});
  useLayoutEffect(()=>()=>active.current?.abort(),[]);
  useLayoutEffect(()=>{active.current?.abort();setState({busy:false,error:'',page:null,tokens:[],index:0})},[region]);
  async function run(tokens,index) {
    active.current?.abort();
    const controller=new AbortController();active.current=controller;
    setState(s=>({...s,busy:true,error:''}));
    try {
      const response=await request('/Search',{method:'POST',signal:controller.signal,headers:{'X-Simulator-Service':'resource-explorer-2','X-Simulator-Region':region,'Content-Type':'application/json'},
        body:JSON.stringify(searchInput({query,viewArn:view,nextToken:tokens[index]||''}))});
      const body=JSON.parse((await response.text())||'{}');
      if(!response.ok)throw Error(body.message||body.Message||'Search failed.');
      const page=searchPage(body);
      if(active.current===controller)setState({busy:false,error:'',page,tokens:page.next?[...tokens.slice(0,index+1),page.next]:tokens.slice(0,index+1),index});
    } catch(error) {
      if(active.current===controller)setState(s=>({...s,busy:false,error:error.message}));
    }
  }
  const {busy,error,page,tokens,index}=state;
  return <Container header={<Header variant="h2" description={t('Reads the resources stored in this simulator now. Free-form keywords are not supported.','このシミュレーターに現在保存されているリソースを検索します。自由入力のキーワードは使えません。')}>{t('Resource search','リソース検索')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Query','クエリ')} description={t('For example service:codeconnections tag:env=prod','例: service:codeconnections tag:env=prod')}>
        <Input value={query} onChange={e=>setQuery(e.detail.value)} onKeyDown={e=>{if(e.detail.key==='Enter'&&!busy)run([],0)}} placeholder="region:us-east-1 -service:ec2"/>
      </FormField>
      <FormField label={t('View ARN (default view when empty)','ビュー ARN (空欄ならデフォルトビュー)')}>
        <Input value={view} onChange={e=>setView(e.detail.value)}/>
      </FormField>
      <Button variant="primary" disabled={busy} onClick={()=>run([],0)}>{t('Search','検索')}</Button>
      {error&&<Alert type="error" header={t('Search was not run','検索を実行できませんでした')}>{error}</Alert>}
      {page&&<Table loading={busy} loadingText={t('Searching','検索中')} trackBy="arn" items={page.rows}
        ariaLabels={{tableLabel:t('Search results','検索結果')}}
        header={<Header counter={'('+countLabel(page)+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy||index===0} onClick={()=>run(tokens,index-1)}>{t('Previous','前へ')}</Button>
          <Button disabled={busy||!page.next} onClick={()=>run(tokens,index+1)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Matching resources','一致したリソース')}</Header>}
        empty={<Box>{t('No stored resource matches.','一致する保存済みリソースはありません。')}</Box>}
        columnDefinitions={[
          {id:'arn',header:'ARN',minWidth:280,cell:r=><code>{r.arn}</code>},
          {id:'type',header:t('Resource type','リソースタイプ'),minWidth:200,cell:r=>r.type},
          {id:'region',header:t('Region','リージョン'),minWidth:120,cell:r=>r.region},
          {id:'tags',header:t('Tags','タグ'),minWidth:160,cell:r=>r.tags||'-'}]}/>}
    </SpaceBetween>
  </Container>;
}
